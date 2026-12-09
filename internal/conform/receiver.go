package conform

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// receiver takes callbacks at /cb/{nonce} and keeps each attempt.
type receiver struct {
	srv  *http.Server
	mu   sync.Mutex
	hits map[string][]hit
	fail map[string]int // nonce -> attempts still to refuse with 500
	wake chan struct{}
}

type hit struct {
	at     time.Time
	header http.Header
	body   []byte
}

func listen(addr string) (*receiver, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	rc := &receiver{hits: map[string][]hit{}, fail: map[string]int{}, wake: make(chan struct{})}
	rc.srv = &http.Server{Handler: rc, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = rc.srv.Serve(ln) }()
	return rc, nil
}

func (rc *receiver) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = rc.srv.Shutdown(ctx)
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n, ok := strings.CutPrefix(r.URL.Path, "/cb/")
	if !ok || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	rc.mu.Lock()
	rc.hits[n] = append(rc.hits[n], hit{at: time.Now(), header: r.Header.Clone(), body: body})
	refuse := rc.fail[n] > 0
	if refuse {
		rc.fail[n]--
	}
	close(rc.wake)
	rc.wake = make(chan struct{})
	rc.mu.Unlock()
	if refuse {
		http.Error(w, "refused on purpose", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (rc *receiver) failFirst(n string, attempts int) {
	rc.mu.Lock()
	rc.fail[n] = attempts
	rc.mu.Unlock()
}

// await waits until nonce n had count attempts, or budget ran out; it returns the attempts so far.
func (rc *receiver) await(ctx context.Context, n string, count int, budget time.Duration) []hit {
	deadline := time.After(budget)
	for {
		rc.mu.Lock()
		hits := append([]hit(nil), rc.hits[n]...)
		wake := rc.wake
		rc.mu.Unlock()
		if len(hits) >= count {
			return hits
		}
		select {
		case <-wake:
		case <-deadline:
			return hits
		case <-ctx.Done():
			return hits
		}
	}
}

// verify checks a callback's signature as a receiver would (spec section 13.3).
func verify(token string, h http.Header, body []byte) bool {
	id, ts := h.Get("webhook-id"), h.Get("webhook-timestamp")
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte(id + "." + ts + "."))
	m.Write(body)
	want := base64.StdEncoding.EncodeToString(m.Sum(nil))
	for _, part := range strings.Fields(h.Get("webhook-signature")) {
		if sig, ok := strings.CutPrefix(part, "v1,"); ok && hmac.Equal([]byte(sig), []byte(want)) {
			return true
		}
	}
	return false
}
