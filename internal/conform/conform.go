// Package conform checks a server against Ask 1.0 (spec/ask-1.0.md) over HTTP. It needs a channel address; the
// checks that need a person answering, a callback receiver or the MCP binding run when those are given.
package conform

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config is what the checks run against.
type Config struct {
	// Channel is the channel address. Required.
	Channel string
	// Answer answers the ask of message id as the person would, and returns the server's JSON response: the ask
	// object, or an error object. Nil: the checks that need an answer are skipped.
	Answer func(ctx context.Context, id int64, answer string) (json.RawMessage, error)
	// Callback is a receiver for callbacks: CallbackURL is its public https address, served at CallbackListen.
	// Empty: the callback delivery checks are skipped.
	CallbackListen, CallbackURL string
	// SkipCallbackAddressChecks skips the checks that private and http callback addresses are refused, for a
	// server run with local callbacks allowed.
	SkipCallbackAddressChecks bool
	// MCPURL and MCPToken reach the MCP binding. Empty: the MCP checks are skipped.
	MCPURL, MCPToken string
	// BeatWait is how long the check of the held call's spaces holds: longer than the server's beat. Default 12 s.
	BeatWait time.Duration
	// ExpiryBudget is how long to wait for an ask to expire on its own (servers may sweep once a minute).
	// Default 150 s. Negative: skip.
	ExpiryBudget time.Duration
	// Only runs the checks whose names start with one of these.
	Only []string
	// HTTP is the client. Default: 2-minute timeout.
	HTTP *http.Client
	// Progress, when set, is told each result as it is known.
	Progress func(Result)
}

// Result is one check's outcome.
type Result struct {
	Name     string
	Outcome  string // "pass", "fail" or "skip"
	Detail   string
	Duration time.Duration
}

// T is one check's state.
type T struct {
	ctx    context.Context
	cfg    *Config
	r      *runner
	failed []string
	skip   string
}

// Errorf records a failure and goes on.
func (t *T) Errorf(format string, args ...any) { t.failed = append(t.failed, fmt.Sprintf(format, args...)) }

// Skip ends the check as skipped.
func (t *T) Skip(reason string) { t.skip = reason; panic(skipped{}) }

// Fatalf records a failure and ends the check.
func (t *T) Fatalf(format string, args ...any) { t.Errorf(format, args...); panic(fatal{}) }

type skipped struct{}
type fatal struct{}

type check struct {
	name string
	fn   func(t *T)
}

type runner struct {
	cfg    *Config
	token  string
	client *http.Client
	cb     *receiver
	mu     sync.Mutex
}

// Run runs the checks.
func Run(ctx context.Context, cfg Config) []Result {
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 17 * time.Minute}
	}
	if cfg.BeatWait == 0 {
		cfg.BeatWait = 12 * time.Second
	}
	if cfg.ExpiryBudget == 0 {
		cfg.ExpiryBudget = 150 * time.Second
	}
	r := &runner{cfg: &cfg, client: cfg.HTTP}
	if u, err := url.Parse(cfg.Channel); err == nil {
		r.token = u.Path[strings.LastIndex(u.Path, "/")+1:]
	}
	if cfg.CallbackListen != "" && cfg.CallbackURL != "" {
		cb, err := listen(cfg.CallbackListen)
		if err != nil {
			return []Result{{Name: "callback.listen", Outcome: "fail", Detail: err.Error()}}
		}
		defer cb.close()
		r.cb = cb
	}
	var results []Result
	var mu sync.Mutex
	add := func(res Result) {
		mu.Lock()
		results = append(results, res)
		mu.Unlock()
		if cfg.Progress != nil {
			cfg.Progress(res)
		}
	}
	// The slow checks wait on the server's own clock; they run beside the rest.
	var wg sync.WaitGroup
	for _, c := range slowChecks {
		if !r.selected(c.name) {
			continue
		}
		wg.Add(1)
		go func() { defer wg.Done(); add(r.run(ctx, c)) }()
	}
	for _, c := range checks {
		if r.selected(c.name) {
			add(r.run(ctx, c))
		}
	}
	wg.Wait()
	return results
}

func (r *runner) selected(name string) bool {
	if len(r.cfg.Only) == 0 {
		return true
	}
	for _, p := range r.cfg.Only {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func (r *runner) run(ctx context.Context, c check) (res Result) {
	t := &T{ctx: ctx, cfg: r.cfg, r: r}
	start := time.Now()
	defer func() {
		res.Name, res.Duration = c.name, time.Since(start).Round(100*time.Millisecond)
		if p := recover(); p != nil {
			switch p.(type) {
			case skipped, fatal:
			default:
				t.Errorf("panic: %v", p)
			}
		}
		switch {
		case len(t.failed) > 0:
			res.Outcome, res.Detail = "fail", r.redact(strings.Join(t.failed, "; "))
		case t.skip != "":
			res.Outcome, res.Detail = "skip", t.skip
		default:
			res.Outcome = "pass"
		}
	}()
	c.fn(t)
	return
}

// redact keeps the channel's token, a secret, out of what is printed.
func (r *runner) redact(s string) string {
	if r.token != "" {
		s = strings.ReplaceAll(s, r.token, "<token>")
	}
	if r.cfg.MCPToken != "" {
		s = strings.ReplaceAll(s, r.cfg.MCPToken, "<mcp-token>")
	}
	return s
}

// Response is an HTTP response, read.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	JSON   map[string]any
	Took   time.Duration
}

// Code is an error response's code, or "".
func (r Response) Code() string { s, _ := r.JSON["code"].(string); return s }

// send posts to the channel, sleeping out a 429 with Retry-After.
func (t *T) send(header map[string]string, body []byte) Response {
	return t.do(http.MethodPost, t.cfg.Channel, header, body)
}

func (t *T) do(method, u string, header map[string]string, body []byte) Response {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(t.ctx, method, u, bytes.NewReader(body))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		for k, v := range header {
			req.Header.Set(k, v)
		}
		if _, ok := header["Content-Type"]; !ok && body != nil {
			req.Header.Set("Content-Type", "text/plain; charset=utf-8")
		}
		start := time.Now()
		resp, err := t.r.client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		out := Response{Status: resp.StatusCode, Header: resp.Header, Body: b, Took: time.Since(start)}
		_ = json.Unmarshal(b, &out.JSON)
		if out.Status == http.StatusTooManyRequests && attempt < 5 {
			wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			if wait <= 0 || wait > 120 {
				wait = 30
			}
			select {
			case <-time.After(time.Duration(wait) * time.Second):
			case <-t.ctx.Done():
				t.Fatalf("stopped")
			}
			continue
		}
		return out
	}
}

func (t *T) status(id int64, wait int) Response {
	u := t.cfg.Channel + "/messages/" + strconv.FormatInt(id, 10)
	if wait > 0 {
		u += "?wait=" + strconv.Itoa(wait)
	}
	return t.do(http.MethodGet, u, nil, nil)
}

// sendOK sends and expects a kept message; it returns the id and the response.
func (t *T) sendOK(header map[string]string, body string) (int64, Response) {
	r := t.send(header, []byte(body))
	if r.Status != http.StatusAccepted && r.Status != http.StatusOK {
		t.Fatalf("send answered %d, want 202: %s", r.Status, short(r.Body))
	}
	id := num(r.JSON["id"])
	if id <= 0 {
		t.Fatalf("send answered no id: %s", short(r.Body))
	}
	return id, r
}

func (t *T) wantErr(r Response, status int, code string) {
	if r.Status != status || r.Code() != code {
		t.Errorf("answered %d %q, want %d %s: %s", r.Status, r.Code(), status, code, short(r.Body))
		return
	}
	for _, k := range []string{"kind", "message"} {
		if s, _ := r.JSON[k].(string); s == "" {
			t.Errorf("the error has no %s: %s", k, short(r.Body))
		}
	}
	if _, ok := r.JSON["retryable"].(bool); !ok {
		t.Errorf("the error has no retryable: %s", short(r.Body))
	}
}

func (t *T) answer(id int64, answer string) map[string]any {
	if t.cfg.Answer == nil {
		t.Skip("no way to answer: give an answer command")
	}
	raw, err := t.cfg.Answer(t.ctx, id, answer)
	if err != nil {
		t.Fatalf("answering: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("the answer command printed no JSON: %s", short(raw))
	}
	return out
}

func short(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func num(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	}
	return 0
}

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }

func str(v any) string { s, _ := v.(string); return s }

func parseTime(v any) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, str(v))
	return t, err == nil
}

func randomToken() string {
	var b [20]byte
	_, _ = rand.Read(b[:])
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
}

func nonce() string { return randomToken()[:12] }

// askOf reads a response's ask object and fails when there is none.
func (t *T) askOf(r Response) map[string]any {
	a := obj(r.JSON["ask"])
	if a == nil {
		t.Fatalf("no ask in %s", short(r.Body))
	}
	return a
}

// wantAsk compares fields of an ask object.
func (t *T) wantAsk(a map[string]any, want map[string]any) {
	for k, w := range want {
		got, ok := a[k]
		if !ok {
			t.Errorf("the ask has no %s", k)
			continue
		}
		if !same(got, w) {
			t.Errorf("ask.%s is %s, want %s", k, js(got), js(w))
		}
	}
}

func same(a, b any) bool {
	ja, jb := js(a), js(b)
	return ja == jb
}

func js(v any) string {
	if s, ok := v.([]string); ok {
		l := make([]any, len(s))
		for i := range s {
			l[i] = s[i]
		}
		v = l
	}
	if i, ok := v.(int); ok {
		v = float64(i)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// near says whether d is within tol of want.
func near(d, want, tol time.Duration) bool { return math.Abs(float64(d-want)) <= float64(tol) }

func form(fields map[string]string) (string, []byte) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for k, v := range fields {
		_ = w.WriteField(k, v)
	}
	_ = w.Close()
	return w.FormDataContentType(), b.Bytes()
}
