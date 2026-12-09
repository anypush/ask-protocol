package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anypush/ask-protocol/internal/conform"
)

type fixture struct {
	srv     *Server
	http    *httptest.Server
	store   *Store
	channel Channel
	key     string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	store, err := Open(filepath.Join(t.TempDir(), "askd.db"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(ctx, store, Config{Beat: time.Second, RatePerMinute: -1, Sweep: 200 * time.Millisecond,
		CallbackPoll: 100 * time.Millisecond, CallbackBackoff: []time.Duration{300 * time.Millisecond, time.Second},
		LocalCallbacks: true})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	done := make(chan struct{})
	go func() { srv.Run(ctx); close(done) }()
	t.Cleanup(func() {
		srv.Close()
		hs.Close()
		cancel()
		<-done
		store.Close()
	})
	ch, err := store.AddChannel(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	key, err := store.AddPerson(ctx, "me")
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{srv: srv, http: hs, store: store, channel: ch, key: key}
}

func (f *fixture) address() string { return ChannelAddress(f.http.URL, f.channel.Token) }

func (f *fixture) answerAPI(ctx context.Context, id int64, answer string) (json.RawMessage, error) {
	body, _ := json.Marshal(map[string]string{"answer": answer})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, f.http.URL+"/api/messages/"+strconv.FormatInt(id, 10)+"/answer", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

func freeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// TestConformance runs the whole conformance suite against the reference server.
func TestConformance(t *testing.T) {
	if testing.Short() {
		t.Skip("the suite holds calls for seconds")
	}
	f := newFixture(t)
	cb := freeAddr(t)
	results := conform.Run(context.Background(), conform.Config{
		Channel: f.address(), Answer: f.answerAPI, CallbackListen: cb, CallbackURL: "http://" + cb,
		SkipCallbackAddressChecks: true, MCPURL: f.http.URL + "/mcp", MCPToken: f.channel.Token,
		BeatWait: 2 * time.Second, ExpiryBudget: 10 * time.Second,
	})
	if len(results) < 50 {
		t.Errorf("only %d checks ran", len(results))
	}
	for _, r := range results {
		t.Logf("%-4s %-34s %v", r.Outcome, r.Name, r.Duration)
		switch r.Outcome {
		case "fail":
			t.Errorf("%s: %s", r.Name, r.Detail)
		case "skip":
			t.Errorf("%s skipped: %s", r.Name, r.Detail)
		}
	}
}

// TestConformanceRefusesLocalCallbacks checks the callback address rules with local callbacks off.
func TestConformanceRefusesLocalCallbacks(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "askd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv, err := New(ctx, store, Config{RatePerMinute: -1})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	ch, _ := store.AddChannel(ctx, "test")
	for _, r := range conform.Run(ctx, conform.Config{Channel: ChannelAddress(hs.URL, ch.Token), Only: []string{"ask.callback-refused"}}) {
		if r.Outcome != "pass" {
			t.Errorf("%s: %s %s", r.Name, r.Outcome, r.Detail)
		}
	}
}

func send(t *testing.T, f *fixture, header map[string]string, body string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.address(), strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send answered %d: %v", resp.StatusCode, out)
	}
	return out
}

func TestCapabilityAnswer(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	me, _ := f.store.PersonByKey(ctx, f.key)

	open := int64(send(t, f, map[string]string{"Actions": "Yes, No"}, "Open?")["id"].(float64))
	secret := int64(send(t, f, map[string]string{"Actions": "Yes, No", "Sensitive": "yes"}, "Secret?")["id"].(float64))

	post := func(capability, answer string) (int, map[string]any) {
		resp, err := http.Post(f.http.URL+"/answers/"+capability, "text/plain", strings.NewReader(answer))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if st, out := post(f.srv.Capability(open, me.ID), "yes"); st != 200 || out["answered_via"] != "notification" || out["answered_by"] != "me" {
		t.Errorf("capability answer: %d %v", st, out)
	}
	if st, out := post(f.srv.Capability(secret, me.ID), "yes"); st != 403 || out["code"] != "app_ask_sensitive" {
		t.Errorf("capability answer to a sensitive ask: %d %v", st, out)
	}
	forged := f.srv.Capability(open, me.ID)
	forged = forged[:len(forged)-1] + map[bool]string{true: "a", false: "b"}[!strings.HasSuffix(forged, "a")]
	if st, _ := post(forged, "yes"); st != 404 {
		t.Errorf("a forged capability answered %d, want 404", st)
	}
	other := f.srv.Capability(secret, me.ID)
	if st, _ := post(strings.Replace(other, strconv.FormatInt(secret, 10)+".", strconv.FormatInt(open, 10)+".", 1), "no"); st != 404 {
		t.Errorf("a capability moved to another message answered %d, want 404", st)
	}
	raw, _ := f.answerAPI(ctx, secret, "No")
	var a map[string]any
	_ = json.Unmarshal(raw, &a)
	if a["answered_via"] != "app" || a["answer"] != "No" {
		t.Errorf("app answer to a sensitive ask: %s", raw)
	}
}

func TestAPIRefusesWithoutKey(t *testing.T) {
	f := newFixture(t)
	for _, k := range []string{"", "ask_wrong"} {
		req, _ := http.NewRequest(http.MethodGet, f.http.URL+"/api/messages", nil)
		if k != "" {
			req.Header.Set("Authorization", "Bearer "+k)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("key %q answered %d, want 401", k, resp.StatusCode)
		}
	}
}

func TestEventsAndMessages(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.http.URL+"/api/events", nil)
	req.Header.Set("Authorization", "Bearer "+f.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type %q", ct)
	}
	events := make(chan [2]string, 8)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		var name string
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				name = v
			}
			if v, ok := strings.CutPrefix(line, "data: "); ok {
				events <- [2]string{name, v}
			}
		}
	}()
	time.Sleep(200 * time.Millisecond)
	id := int64(send(t, f, map[string]string{"Actions": "Yes, No", "Title": "Build"}, "Deploy?")["id"].(float64))
	next := func(want string) map[string]any {
		for {
			select {
			case e := <-events:
				if e[0] != want {
					continue
				}
				var out map[string]any
				_ = json.Unmarshal([]byte(e[1]), &out)
				return out
			case <-ctx.Done():
				t.Fatalf("no %s event", want)
			}
		}
	}
	m := next("message")
	if int64(m["id"].(float64)) != id || m["message"] != "Deploy?" || m["title"] != "Build" {
		t.Errorf("message event: %v", m)
	}
	if u, _ := m["answer_url"].(string); !strings.Contains(u, "/answers/") {
		t.Errorf("message event has no answer_url: %v", m)
	}
	if _, err := f.answerAPI(ctx, id, "Yes"); err != nil {
		t.Fatal(err)
	}
	a := next("ask")
	if int64(a["id"].(float64)) != id || a["ask"].(map[string]any)["answer"] != "Yes" {
		t.Errorf("ask event: %v", a)
	}

	// The list carries the message, and reading it marks it delivered.
	lreq, _ := http.NewRequest(http.MethodGet, f.http.URL+"/api/messages", nil)
	lreq.Header.Set("Authorization", "Bearer "+f.key)
	lresp, err := http.DefaultClient.Do(lreq)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Messages []map[string]any `json:"messages"`
	}
	_ = json.NewDecoder(lresp.Body).Decode(&list)
	lresp.Body.Close()
	if len(list.Messages) != 1 {
		t.Fatalf("the list has %d messages", len(list.Messages))
	}
	sresp, err := http.Get(f.address() + "/messages/" + strconv.FormatInt(id, 10))
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	_ = json.NewDecoder(sresp.Body).Decode(&st)
	sresp.Body.Close()
	if st["delivered"] != true {
		t.Errorf("not delivered after the list was read: %v", st)
	}
}

func TestInboxAnswer(t *testing.T) {
	f := newFixture(t)
	id := int64(send(t, f, map[string]string{"Actions": "Yes, No"}, "From the inbox?")["id"].(float64))
	jar := &cookieJar{c: map[string]*http.Cookie{}}
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err := client.PostForm(f.http.URL+"/inbox/sign-in", url.Values{"key": {f.key}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign-in answered %d", resp.StatusCode)
	}
	page, err := client.Get(f.http.URL + "/inbox")
	if err != nil {
		t.Fatal(err)
	}
	html, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if !bytes.Contains(html, []byte("From the inbox?")) {
		t.Fatalf("the inbox does not show the message")
	}
	i := bytes.Index(html, []byte(`name="csrf" value="`))
	if i < 0 {
		t.Fatalf("the inbox has no csrf field")
	}
	rest := html[i+len(`name="csrf" value="`):]
	csrf := string(rest[:bytes.IndexByte(rest, '"')])

	answer := func(token string) int {
		req, _ := http.NewRequest(http.MethodPost, f.http.URL+"/inbox/answer/"+strconv.FormatInt(id, 10),
			strings.NewReader(url.Values{"choice": {"No"}, "csrf": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", f.http.URL)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if st := answer("wrong"); st != http.StatusForbidden {
		t.Errorf("a wrong csrf token answered %d, want 403", st)
	}
	if st := answer(csrf); st != http.StatusSeeOther {
		t.Errorf("the inbox answer answered %d, want 303", st)
	}
	m, _, _ := f.store.Message(context.Background(), id)
	if m.Ask == nil || m.Ask.Answer == nil || *m.Ask.Answer != "No" || m.Ask.AnsweredVia == nil || *m.Ask.AnsweredVia != "app" {
		t.Errorf("the ask after the inbox answer: %+v", m.Ask)
	}
}

type cookieJar struct{ c map[string]*http.Cookie }

func (j *cookieJar) SetCookies(_ *url.URL, cs []*http.Cookie) {
	for _, c := range cs {
		j.c[c.Name] = c
	}
}

func (j *cookieJar) Cookies(*url.URL) []*http.Cookie {
	var out []*http.Cookie
	for _, c := range j.c {
		if c.MaxAge >= 0 {
			out = append(out, c)
		}
	}
	return out
}
