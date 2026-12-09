package server

import (
	"context"
	"crypto/hmac"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The answer side (spec section 10 leaves its wire to the server): a minimal web inbox, a JSON API with the
// person's key as a bearer token, and a server-sent event stream. This is how a person reads and answers on a
// self-hosted server; a phone app would use the API, the stream and the answer capabilities.

const sessionCookie = "askd_session"

const sessionLife = 30 * 24 * time.Hour

func (s *Server) newSession(personID int64) string {
	v := itoa(personID) + "." + strconv.FormatInt(time.Now().Add(sessionLife).Unix(), 10)
	return v + "." + s.mac("session", v)
}

func (s *Server) sessionPerson(r *http.Request) (Person, string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return Person{}, "", false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 || !hmac.Equal([]byte(s.mac("session", parts[0]+"."+parts[1])), []byte(parts[2])) {
		return Person{}, "", false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return Person{}, "", false
	}
	id, _ := strconv.ParseInt(parts[0], 10, 64)
	p, ok := s.store.PersonByID(r.Context(), id)
	return p, c.Value, ok
}

func (s *Server) csrf(session string) string { return s.mac("csrf", session) }

// sameOrigin refuses a form posted from another site, beside the SameSite cookie and the form token.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" || o == "null" {
		return r.Header.Get("Sec-Fetch-Site") == "" || r.Header.Get("Sec-Fetch-Site") == "same-origin"
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

func (s *Server) secureCookie(r *http.Request) bool {
	return r.TLS != nil || strings.HasPrefix(s.cfg.BaseURL, "https://")
}

// apiPerson is the person a bearer key names, or for a GET the signed-in person of the inbox (an EventSource
// cannot send a header).
func (s *Server) apiPerson(r *http.Request) (Person, bool) {
	if key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return s.store.PersonByKey(r.Context(), key)
	}
	if r.Method == http.MethodGet {
		p, _, ok := s.sessionPerson(r)
		return p, ok
	}
	return Person{}, false
}

// messageOut is a message as the person's client reads it.
type messageOut struct {
	ID        int64      `json:"id"`
	Channel   channelOut `json:"channel"`
	CreatedAt time.Time  `json:"created_at"`
	Title     string     `json:"title,omitempty"`
	Message   string     `json:"message"`
	Priority  string     `json:"priority"`
	URL       string     `json:"url,omitempty"`
	Ask       *AskJSON   `json:"ask,omitempty"`
	// AnswerURL answers the ask without signing in (section 10.3), for a notification's buttons. Absent for a
	// sensitive ask and once the ask stopped waiting.
	AnswerURL string `json:"answer_url,omitempty"`
}

type channelOut struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (s *Server) messageOut(r *http.Request, p Person, m Message) messageOut {
	out := messageOut{ID: m.ID, Channel: channelOut{m.ChannelID, m.ChannelName}, CreatedAt: ms(m.CreatedAt), Title: m.Title,
		Message: m.Body, Priority: m.Priority, URL: m.URL, Ask: askJSON(m.Ask)}
	if m.Ask != nil && m.Ask.Status == "waiting" && !m.Ask.Sensitive {
		out.AnswerURL = s.base(r) + "/answers/" + s.Capability(m.ID, p.ID)
	}
	return out
}

func (s *Server) deliver(ctx context.Context, ms []Message) {
	var ids []int64
	for _, m := range ms {
		if m.DeliveredAt == nil {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) > 0 {
		if err := s.store.MarkDelivered(ctx, ids...); err != nil {
			s.cfg.Log.Error("marking delivered", "err", err)
		}
	}
}

// handleAPIMessages is GET /api/messages[?before=id][&limit=n]: the newest messages first.
func (s *Server) handleAPIMessages(w http.ResponseWriter, r *http.Request) {
	p, ok := s.apiPerson(r)
	if !ok {
		writeErr(w, errSignIn)
		return
	}
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	ms, err := s.store.Messages(r.Context(), 0, before, 0, limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.deliver(r.Context(), ms)
	out := make([]messageOut, 0, len(ms))
	for _, m := range ms {
		out = append(out, s.messageOut(r, p, m))
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": out})
}

// handleAPIEvents is GET /api/events: a server-sent event stream. "message" events carry a new message and the
// message's id as the event id, so a client that reconnects with Last-Event-ID gets what it missed; "ask"
// events carry a message whose ask changed.
func (s *Server) handleAPIEvents(w http.ResponseWriter, r *http.Request) {
	p, ok := s.apiPerson(r)
	if !ok {
		writeErr(w, errSignIn)
		return
	}
	events, stop := s.hub.subscribe()
	defer stop()
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(kind string, m Message) {
		b, _ := json.Marshal(s.messageOut(r, p, m))
		if kind == "message" {
			fmt.Fprintf(w, "id: %d\n", m.ID)
		}
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
	}
	last, _ := strconv.ParseInt(first(r.Header.Get("Last-Event-ID"), r.URL.Query().Get("after")), 10, 64)
	if last > 0 {
		ms, err := s.store.Messages(r.Context(), 0, 0, last, 200)
		if err != nil {
			return
		}
		s.deliver(r.Context(), ms)
		for _, m := range ms {
			send("message", m)
		}
	}
	fmt.Fprint(w, ": ready\n\n")
	_ = rc.Flush()
	beat := time.NewTicker(15 * time.Second)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.closing:
			return
		case <-beat.C:
			fmt.Fprint(w, ": beat\n\n")
		case e := <-events:
			m, ok, err := s.store.Message(r.Context(), e.MessageID)
			if err != nil || !ok {
				continue
			}
			if e.Kind == "message" {
				s.deliver(r.Context(), []Message{m})
			}
			send(e.Kind, m)
		}
		if rc.Flush() != nil {
			return
		}
	}
}

//go:embed inbox.html
var inboxHTML string

//go:embed inbox.js
var inboxJS string

var inboxTmpl = template.Must(template.New("inbox").Funcs(template.FuncMap{
	"when": func(t time.Time) string { return t.Local().Format("2 Jan 15:04") },
	"left": func(t time.Time) string {
		d := time.Until(t).Round(time.Minute)
		if d <= 0 {
			return "closing"
		}
		return "open " + strings.TrimSuffix(d.String(), "0s")
	},
	"deref": func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	},
}).Parse(inboxHTML))

type inboxPage struct {
	Person   *Person
	CSRF     string
	Messages []messageOut
	Notice   string
	Error    string
}

var notices = map[string]string{
	"answered":           "Answer sent.",
	"app_ask_answered":   "This question was already answered.",
	"app_ask_cancelled":  "The sender took this question back.",
	"app_ask_expired":    "This question is closed: its time ran out.",
	"app_answer_invalid": "That answer is not one this question takes.",
	"app_ask_unknown":    "There is no question here to answer.",
	"signin":             "That key does not sign anyone in.",
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Cache-Control", "no-store")
	page := inboxPage{}
	if code := r.URL.Query().Get("said"); code != "" {
		if code == "answered" {
			page.Notice = notices[code]
		} else {
			page.Error = notices[code]
		}
	}
	p, session, ok := s.sessionPerson(r)
	if ok {
		page.Person, page.CSRF = &p, s.csrf(session)
		ms, err := s.store.Messages(r.Context(), 0, 0, 0, 50)
		if err != nil {
			http.Error(w, "The inbox could not be read.", http.StatusInternalServerError)
			return
		}
		s.deliver(r.Context(), ms)
		for _, m := range ms {
			page.Messages = append(page.Messages, s.messageOut(r, p, m))
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := inboxTmpl.Execute(w, page); err != nil {
		s.cfg.Log.Error("inbox", "err", err)
	}
}

// handleInboxJS serves the inbox's script: it reloads the page when something changes.
func (s *Server) handleInboxJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	_, _ = w.Write([]byte(inboxJS))
}

func (s *Server) handleSignIn(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "This form was sent from another site.", http.StatusForbidden)
		return
	}
	p, ok := s.store.PersonByKey(r.Context(), r.PostFormValue("key"))
	if !ok {
		http.Redirect(w, r, "/inbox?said=signin", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: s.newSession(p.ID), Path: "/", HttpOnly: true,
		Secure: s.secureCookie(r), SameSite: http.SameSiteStrictMode, MaxAge: int(sessionLife.Seconds())})
	http.Redirect(w, r, "/inbox", http.StatusSeeOther)
}

func (s *Server) handleSignOut(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "This form was sent from another site.", http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, Secure: s.secureCookie(r),
		SameSite: http.SameSiteStrictMode, MaxAge: -1})
	http.Redirect(w, r, "/inbox", http.StatusSeeOther)
}

func (s *Server) handleInboxAnswer(w http.ResponseWriter, r *http.Request) {
	p, session, ok := s.sessionPerson(r)
	if !ok {
		http.Redirect(w, r, "/inbox", http.StatusSeeOther)
		return
	}
	if !sameOrigin(r) || !hmac.Equal([]byte(r.PostFormValue("csrf")), []byte(s.csrf(session))) {
		http.Error(w, "This form was sent from another site, or is too old: reload the inbox.", http.StatusForbidden)
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	answer := r.PostFormValue("choice")
	if answer == "" {
		answer = r.PostFormValue("reply")
	}
	said := "answered"
	if _, err := s.answer(r.Context(), id, answer, "app", &p.Name); err != nil {
		var e *Error
		if !errors.As(err, &e) {
			http.Error(w, "The answer could not be recorded. Try again.", http.StatusInternalServerError)
			return
		}
		said = e.Code
	}
	http.Redirect(w, r, "/inbox?said="+said+"#m"+itoa(id), http.StatusSeeOther)
}
