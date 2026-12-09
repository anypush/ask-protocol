package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"github.com/anypush/ask-protocol/internal/ask"
)

// Version is the server's version, in its User-Agent.
var Version = "1.0.0"

// callbackClient makes callback attempts (section 13.4): 10 s each, no redirects, and only to public addresses,
// checked on the address actually dialled so that a name resolving inside the server's network is refused.
func callbackClient(local bool) *http.Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	if !local {
		d.Control = func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil {
				return fmt.Errorf("callback: %s is not an IP address", host)
			}
			if why := ask.Reserved(ip); why != "" {
				return fmt.Errorf("callback: %s is a %s address", host, why)
			}
			return nil
		}
	}
	tr := &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 5 * time.Second, MaxIdleConns: 10,
		IdleConnTimeout: 30 * time.Second, ForceAttemptHTTP2: true}
	return &http.Client{Transport: tr, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Sign is the callback signature (section 13.3): Standard Webhooks, keyed by the channel token.
func Sign(token, webhookID string, timestamp int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte(webhookID + "." + strconv.FormatInt(timestamp, 10) + "."))
	m.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) callbackLoop(ctx context.Context) {
	t := time.NewTicker(s.cfg.CallbackPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		due, err := s.store.ClaimCallbacks(ctx, 20, time.Minute)
		if err != nil {
			if ctx.Err() == nil {
				s.cfg.Log.Error("claiming callbacks", "err", err)
			}
			continue
		}
		for _, d := range due {
			go s.attemptCallback(context.WithoutCancel(ctx), d)
		}
	}
}

func (s *Server) attemptCallback(ctx context.Context, d dueCallback) {
	attempts := d.Attempts + 1
	failure := ""
	if err := s.postCallback(ctx, d); err != nil {
		failure = err.Error()
	}
	var next *time.Time
	if failure != "" && attempts <= len(s.cfg.CallbackBackoff) {
		t := time.Now().Add(s.cfg.CallbackBackoff[attempts-1])
		next = &t
	}
	if failure != "" {
		s.cfg.Log.Info("callback failed", "message", d.MessageID, "attempt", attempts, "err", failure, "again", next != nil)
	}
	if err := s.store.CallbackDone(ctx, d.MessageID, attempts, next, failure); err != nil {
		s.cfg.Log.Error("recording a callback", "message", d.MessageID, "err", err)
	}
}

func (s *Server) postCallback(ctx context.Context, d dueCallback) error {
	m, ok, err := s.store.Message(ctx, d.MessageID)
	if err != nil || !ok {
		return errors.Join(errors.New("message gone"), err)
	}
	// Signed with the channel's token as it is now, so a token the person replaced stops signing.
	ch, err := s.store.ChannelByID(ctx, m.ChannelID)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(statusJSON(m))
	id := "ask_" + itoa(m.ID)
	ts := time.Now().Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "askd/"+Version+" (+https://github.com/anypush/ask-protocol)")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("webhook-signature", Sign(ch.Token, id, ts, body))
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the receiver answered %d", resp.StatusCode)
	}
	return nil
}
