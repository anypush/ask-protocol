// Package server is the reference server of Ask 1.0 (spec/ask-1.0.md): channels, messages, asks, held waits,
// status, the signed callback, the MCP binding, and a minimal inbox where a person reads and answers.
package server

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/anypush/ask-protocol/internal/ask"
)

// Config is how a server runs. The zero value of each field means its default.
type Config struct {
	// BaseURL is the server's public address, as senders reach it ("https://ask.example.com"). Empty: the address
	// each request came to.
	BaseURL string
	// Beat is how often a held call writes a space (section 7.1). Default 10 s.
	Beat time.Duration
	// HoldsPerChannel and HoldsTotal bound held calls (section 7.3). Default 10 and 1000.
	HoldsPerChannel, HoldsTotal int
	// RatePerMinute is how many messages a channel may send a minute (section 4.5). Default 60; negative: no limit.
	RatePerMinute int
	// Sweep is how often expired asks are closed (section 11). Default 1 s.
	Sweep time.Duration
	// CallbackPoll is how often due callbacks are looked for. Default 2 s.
	CallbackPoll time.Duration
	// CallbackBackoff is the wait after each failed callback attempt (section 13.4). Default 10s, 1m, 5m, 30m, 2h.
	CallbackBackoff []time.Duration
	// Keep is how long a message is kept. Default 30 days.
	Keep time.Duration
	// LocalCallbacks allows http callbacks and callbacks to addresses that are not public. For testing on one
	// machine only: a server that allows them does not conform.
	LocalCallbacks bool
	Log            *slog.Logger
}

func (c *Config) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&c.Beat, 10*time.Second)
	def(&c.Sweep, time.Second)
	def(&c.CallbackPoll, 2*time.Second)
	def(&c.Keep, 30*24*time.Hour)
	if c.HoldsPerChannel <= 0 {
		c.HoldsPerChannel = 10
	}
	if c.HoldsTotal <= 0 {
		c.HoldsTotal = 1000
	}
	if c.RatePerMinute == 0 {
		c.RatePerMinute = 60
	}
	if len(c.CallbackBackoff) == 0 {
		c.CallbackBackoff = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour}
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
}

// Server serves Ask 1.0.
type Server struct {
	cfg     Config
	store   *Store
	hub     *hub
	secret  []byte
	closing chan struct{}
	once    sync.Once
	client  *http.Client
	rate    rateLimiter
	askOpts ask.Options
}

// New makes a server on a store.
func New(ctx context.Context, store *Store, cfg Config) (*Server, error) {
	cfg.defaults()
	secret, err := store.Secret(ctx)
	if err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, store: store, hub: newHub(), secret: secret, closing: make(chan struct{}),
		client: callbackClient(cfg.LocalCallbacks), rate: rateLimiter{hits: map[int64][]time.Time{}},
		askOpts: ask.Options{LocalCallbacks: cfg.LocalCallbacks}}, nil
}

// Handler is every route.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /h/{token}", s.handleSend)
	mux.HandleFunc("PUT /h/{token}", s.handleSend)
	mux.HandleFunc("GET /h/{token}/messages/{id}", s.handleStatus)
	mux.HandleFunc("POST /mcp", s.handleMCP)
	mux.HandleFunc("GET /mcp", s.handleMCPGet)
	mux.HandleFunc("DELETE /mcp", s.handleMCPGet)
	mux.HandleFunc("POST /answers/{capability}", s.handleCapabilityAnswer)
	mux.HandleFunc("GET /api/messages", s.handleAPIMessages)
	mux.HandleFunc("POST /api/messages/{id}/answer", s.handleAPIAnswer)
	mux.HandleFunc("GET /api/events", s.handleAPIEvents)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/inbox", http.StatusSeeOther) })
	mux.HandleFunc("GET /inbox", s.handleInbox)
	mux.HandleFunc("GET /inbox.js", s.handleInboxJS)
	mux.HandleFunc("POST /inbox/sign-in", s.handleSignIn)
	mux.HandleFunc("POST /inbox/sign-out", s.handleSignOut)
	mux.HandleFunc("POST /inbox/answer/{id}", s.handleInboxAnswer)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		h.ServeHTTP(w, r)
	})
}

// Run closes expired asks, makes callbacks and forgets old messages until ctx ends.
func (s *Server) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.sweepLoop(ctx) }()
	go func() { defer wg.Done(); s.callbackLoop(ctx) }()
	wg.Wait()
}

// Close ends every held call with a pending outcome (section 7.3), so a sender is not left without an answer
// when the server stops.
func (s *Server) Close() { s.once.Do(func() { close(s.closing) }) }

func (s *Server) sweepLoop(ctx context.Context) {
	t := time.NewTicker(s.cfg.Sweep)
	defer t.Stop()
	forget := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		ids, err := s.store.ExpireDue(ctx)
		if err != nil && ctx.Err() == nil {
			s.cfg.Log.Error("expiring asks", "err", err)
		}
		for _, id := range ids {
			s.hub.changed(id)
		}
		if time.Since(forget) > time.Hour {
			forget = time.Now()
			if err := s.store.Forget(ctx, s.cfg.Keep); err != nil && ctx.Err() == nil {
				s.cfg.Log.Error("forgetting old messages", "err", err)
			}
		}
	}
}

// base is the server's public address for a request.
func (s *Server) base(r *http.Request) string {
	if s.cfg.BaseURL != "" {
		return s.cfg.BaseURL
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// ChannelAddress is a channel's address under a base URL.
func ChannelAddress(base, token string) string { return strings.TrimRight(base, "/") + "/h/" + token }

func statusURL(base, token string, id int64) string {
	return ChannelAddress(base, token) + "/messages/" + itoa(id)
}

// rateLimiter counts each channel's sends over the last minute.
type rateLimiter struct {
	mu   sync.Mutex
	hits map[int64][]time.Time
}

// allow records a send, or says in how many seconds the next one is allowed.
func (l *rateLimiter) allow(channelID int64, perMinute int) (retryAfter int, ok bool) {
	if perMinute < 0 {
		return 0, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	hits := l.hits[channelID]
	i := 0
	for i < len(hits) && now.Sub(hits[i]) >= time.Minute {
		i++
	}
	hits = hits[i:]
	if len(hits) >= perMinute {
		l.hits[channelID] = hits
		return int(math.Ceil(time.Minute.Seconds() - now.Sub(hits[0]).Seconds())), false
	}
	l.hits[channelID] = append(hits, now)
	if len(l.hits) > 10000 { // forget idle channels
		for id, h := range l.hits {
			if len(h) == 0 || now.Sub(h[len(h)-1]) >= time.Minute {
				delete(l.hits, id)
			}
		}
	}
	return 0, true
}
