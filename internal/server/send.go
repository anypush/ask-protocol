package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anypush/ask-protocol/internal/ask"
)

// handleSend is POST {channel address} (spec sections 4 to 7).
func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	ch, ok, err := s.store.ChannelByToken(r.Context(), r.PathValue("token"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		writeErr(w, errUnknownChannel)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ask.MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, newErr("too_large", "app_message_too_large", "A message's body is at most 64 KiB."))
			return
		}
		writeErr(w, invalid("The body could not be read."))
		return
	}
	in, fields, err := readSend(r.Header, raw)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := in.check(); err != nil {
		writeErr(w, err)
		return
	}
	a, err := ask.Read(fields, s.askOpts)
	if err != nil {
		writeErr(w, fieldErr(err))
		return
	}
	idem := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(idem) > ask.MaxIdemKeyLen {
		writeErr(w, invalid("The Idempotency-Key is at most 128 bytes."))
		return
	}
	if after, ok := s.rate.allow(ch.ID, s.cfg.RatePerMinute); !ok {
		e := newErr("rate_limited", "app_channel_rate_limited", "This channel sends too many messages. Try again in a minute.")
		e.RetryAfter = after
		writeErr(w, e)
		return
	}
	nm := NewMessage{ChannelID: ch.ID, Title: in.title, Body: in.message, Priority: in.priority, URL: in.url, IdemKey: idem}
	var wait time.Duration
	if a != nil {
		nm.IsAsk, nm.Choices, nm.Reply, nm.Default, nm.Sensitive, nm.Expires, nm.CallbackURL =
			true, a.Choices, a.Reply, a.Default, a.Sensitive, a.Expires, a.Callback
		wait = a.Wait
	}
	id, dup, err := s.store.Insert(r.Context(), nm)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !dup {
		s.hub.publish(Event{Kind: "message", MessageID: id})
	}
	s.answerSend(w, r, ch, id, dup, wait)
}

var errUnknownChannel = newErr("not_found", "app_channel_unknown", "There is no channel at this address.")

func fieldErr(err error) error {
	var fe *ask.FieldError
	if errors.As(err, &fe) {
		return invalid(fe.Error())
	}
	return err
}

// sendInput is a message's own fields, read from any of the three forms.
type sendInput struct {
	message, title, priority, url string
}

func readSend(h http.Header, raw []byte) (sendInput, ask.Fields, error) {
	var in sendInput
	f := askFieldsFromHeaders(h)
	mt, params, _ := mime.ParseMediaType(h.Get("Content-Type"))
	switch {
	case mt == "application/json":
		var body struct {
			Message  string          `json:"message"`
			Title    string          `json:"title"`
			Priority json.RawMessage `json:"priority"`
			URL      string          `json:"url"`
			Click    string          `json:"click"`
			Actions  json.RawMessage `json:"actions"`
			Ask      *jsonAsk        `json:"ask"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return in, f, invalid("The body is not valid JSON.")
		}
		prio, ok := jsonPriority(body.Priority)
		if !ok {
			return in, f, invalid("The priority is low, normal or high.")
		}
		choices, ok := jsonActions(body.Actions)
		if !ok {
			return in, f, invalid("The actions are a list of choices, or a list of link buttons.")
		}
		in = sendInput{message: body.Message, title: body.Title, priority: prio, url: first(body.URL, body.Click)}
		f.Choices = choices
		body.Ask.fill(&f)
	case mt == "multipart/form-data":
		form, err := readForm(raw, params["boundary"])
		if err != nil || strings.TrimSpace(form["message"]) == "" {
			return in, f, invalid("A form's text goes in a field named message.")
		}
		in = sendInput{message: form["message"], title: form["title"], priority: strings.TrimSpace(form["priority"]),
			url: first(form["url"], form["click"])}
		f.Actions = first(form["actions"], f.Actions)
		f.Reply = first(form["reply"], f.Reply)
		f.Default = first(form["default"], f.Default)
		f.Wait = first(form["wait"], f.Wait)
		f.Expires = first(form["expires"], f.Expires)
		f.Sensitive = first(form["sensitive"], f.Sensitive)
		f.Callback = first(form["callback"], f.Callback)
	default:
		in = sendInput{message: string(raw), title: first(h.Get("X-Title"), h.Get("Title")), priority: headerPriority(h),
			url: first(h.Get("X-Url"), h.Get("X-Click"), h.Get("Click"))}
	}
	return in, f, nil
}

// askFieldsFromHeaders reads the ask headers, each with or without the X- prefix (section 5).
func askFieldsFromHeaders(h http.Header) ask.Fields {
	get := func(name string) string { return first(h.Get(name), h.Get("X-"+name)) }
	return ask.Fields{Actions: get("Actions"), Reply: get("Reply"), Default: get("Default"), Wait: get("Wait"),
		Expires: get("Expires"), Sensitive: get("Sensitive"), Callback: get("Callback")}
}

// jsonAsk is a JSON message's ask object. A duration is a string or a number of seconds.
type jsonAsk struct {
	Choices   []string        `json:"choices"`
	Reply     bool            `json:"reply"`
	Default   string          `json:"default"`
	Wait      json.RawMessage `json:"wait"`
	Expires   json.RawMessage `json:"expires"`
	Sensitive bool            `json:"sensitive"`
	Callback  string          `json:"callback"`
}

// fill puts the body's ask over the headers': choices from both, the body's value for the rest.
func (j *jsonAsk) fill(f *ask.Fields) {
	if j == nil {
		return
	}
	f.Choices = append(f.Choices, j.Choices...)
	if j.Reply {
		f.Reply = "yes"
	}
	if j.Sensitive {
		f.Sensitive = "yes"
	}
	f.Default = first(j.Default, f.Default)
	f.Wait = first(jsonDuration(j.Wait), f.Wait)
	f.Expires = first(jsonDuration(j.Expires), f.Expires)
	f.Callback = first(j.Callback, f.Callback)
}

func jsonDuration(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// jsonActions reads a JSON body's actions: a list of strings is the choices; a list of objects is link buttons,
// which are not choices and which this server does not show.
func jsonActions(raw json.RawMessage) ([]string, bool) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, true
	}
	var choices []string
	if json.Unmarshal(raw, &choices) == nil {
		return choices, true
	}
	var buttons []map[string]any
	return nil, json.Unmarshal(raw, &buttons) == nil
}

func jsonPriority(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "normal", true
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		var n json.Number
		if json.Unmarshal(raw, &n) != nil {
			return "", false
		}
		s = n.String()
	}
	return readPriority(s)
}

// readPriority reads a priority: the three words, and the words and numbers 1 to 5 other push tools send.
func readPriority(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "normal", "default", "medium", "3":
		return "normal", true
	case "low", "min", "lowest", "1", "2":
		return "low", true
	case "high", "max", "urgent", "highest", "emergency", "4", "5":
		return "high", true
	}
	return "", false
}

// headerPriority reads X-Priority, then Priority when it is a word this server reads: HTTP clients send
// Priority for their own purposes (RFC 9218).
func headerPriority(h http.Header) string {
	if v := h.Get("X-Priority"); v != "" {
		return v // checked with the other fields, so a wrong one is refused
	}
	if p, ok := readPriority(h.Get("Priority")); ok {
		return p
	}
	return "normal"
}

func readForm(raw []byte, boundary string) (map[string]string, error) {
	if boundary == "" {
		return nil, errors.New("no boundary")
	}
	mr := multipart.NewReader(bytes.NewReader(raw), boundary)
	out := map[string]string{}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		b, err := io.ReadAll(p)
		if err != nil {
			return nil, err
		}
		if name := p.FormName(); name != "" {
			if _, seen := out[name]; !seen {
				out[name] = string(b)
			}
		}
	}
}

func first(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// check checks a message's own fields (section 4.4) and tidies them.
func (in *sendInput) check() error {
	in.message, in.title, in.url = strings.TrimSpace(in.message), strings.TrimSpace(in.title), strings.TrimSpace(in.url)
	if in.message == "" {
		return invalid("The message is required.")
	}
	for _, f := range [...]struct {
		name, v string
		max     int
	}{{"message", in.message, ask.MaxMessageRunes}, {"title", in.title, ask.MaxTitleRunes}} {
		if !ask.IsText(f.v) {
			return invalid("The " + f.name + " must be valid text.")
		}
		if utf8.RuneCountInString(f.v) > f.max {
			return invalid("The " + f.name + " is at most " + strconv.Itoa(f.max) + " characters.")
		}
	}
	p, ok := readPriority(in.priority)
	if !ok {
		return invalid("The priority is low, normal or high.")
	}
	in.priority = p
	if in.url != "" {
		u, err := url.Parse(in.url)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(in.url) > ask.MaxURLLen ||
			!ask.IsText(in.url) {
			return invalid("The url is an http or https address of at most 2048 characters.")
		}
	}
	return nil
}

// answerSend answers a send: at once, or once the ask stops waiting or the wait runs out (section 7).
func (s *Server) answerSend(w http.ResponseWriter, r *http.Request, ch Channel, id int64, dup bool, wait time.Duration) {
	m, ok, err := s.store.Message(r.Context(), id)
	if err != nil || !ok {
		writeErr(w, errInternal)
		return
	}
	su := statusURL(s.base(r), ch.Token, id)
	if wait <= 0 || m.Ask == nil {
		writeJSON(w, http.StatusAccepted, SendJSON{ID: id, Duplicate: dup, StatusURL: su, Ask: askJSON(m.Ask)})
		return
	}
	out := heldJSON{ID: id, Duplicate: dup, StatusURL: su}
	release, ok := s.hub.hold(ch.ID, s.cfg.HoldsPerChannel, s.cfg.HoldsTotal)
	if !ok {
		out.Ask, out.Pending = askJSON(m.Ask), true
		writeJSON(w, http.StatusAccepted, out)
		return
	}
	defer release()
	h := newHolder(w)
	res, m, err := s.waitAsk(r.Context(), h, id, time.Now().Add(wait))
	switch {
	case err != nil:
		h.finish(http.StatusInternalServerError, errInternal)
		return
	case res == waitGone:
		return
	case res == waitClosing:
		out.Ask, out.Pending = askJSON(m.Ask), true
		h.finish(http.StatusAccepted, out)
		return
	case res == waitTimeout:
		if m, err = s.closeWithDefault(r.Context(), m); err != nil {
			h.finish(http.StatusInternalServerError, errInternal)
			return
		}
		out.TimedOut = m.Ask.Status != "answered" && m.Ask.Status != "cancelled"
	default:
		out.TimedOut = m.Ask.Status == "expired"
	}
	out.Ask, out.Answer = askJSON(m.Ask), m.Ask.Answer
	h.finish(http.StatusOK, out)
}

// closeWithDefault closes a waiting ask that has a default, as its expiry would (section 7.2), and reads it
// again. An ask answered in the same moment keeps its answer.
func (s *Server) closeWithDefault(ctx context.Context, m Message) (Message, error) {
	if m.Ask == nil || m.Ask.Status != "waiting" || m.Ask.Default == nil {
		return m, nil
	}
	closed, err := s.store.Expire(ctx, m.ID)
	if err != nil {
		return m, err
	}
	if closed {
		s.hub.changed(m.ID)
	}
	m2, _, err := s.store.Message(ctx, m.ID)
	return m2, err
}

type waitResult int

const (
	waitChanged waitResult = iota // the ask stopped waiting
	waitTimeout                   // the wait ran out
	waitClosing                   // the server is stopping
	waitGone                      // the caller left, or the message is gone
)

// waitAsk waits until the ask of message id stops waiting, until is reached, the server stops or the caller
// leaves. With a holder it writes a space every beat. It returns the message as it is at the end.
func (s *Server) waitAsk(ctx context.Context, h *holder, id int64, until time.Time) (waitResult, Message, error) {
	var beat <-chan time.Time
	if h != nil {
		t := time.NewTicker(s.cfg.Beat)
		defer t.Stop()
		beat = t.C
	}
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	for {
		changed, stop := s.hub.wait(id)
		m, ok, err := s.store.Message(context.WithoutCancel(ctx), id)
		if err != nil || !ok {
			stop()
			if err == nil {
				return waitGone, m, nil
			}
			return waitGone, m, err
		}
		if m.Ask == nil || m.Ask.Status != "waiting" {
			stop()
			return waitChanged, m, nil
		}
		var res waitResult = -1
		select {
		case <-changed:
		case <-beat:
			h.beat()
		case <-timer.C:
			res = waitTimeout
		case <-s.closing:
			res = waitClosing
		case <-ctx.Done():
			res = waitGone
		}
		stop()
		if res >= 0 {
			if res == waitTimeout || res == waitClosing {
				m, _, err = s.store.Message(context.WithoutCancel(ctx), id)
				if m.Ask != nil && m.Ask.Status != "waiting" {
					return waitChanged, m, err
				}
			}
			return res, m, err
		}
	}
}

// holder writes a held call: nothing until the first beat, then 200 and a space each beat (section 7.1).
type holder struct {
	w         http.ResponseWriter
	rc        *http.ResponseController
	committed bool
}

func newHolder(w http.ResponseWriter) *holder {
	return &holder{w: w, rc: http.NewResponseController(w)}
}

func (h *holder) beat() {
	if !h.committed {
		h.committed = true
		hd := h.w.Header()
		hd.Set("Content-Type", "application/json")
		hd.Set("Cache-Control", "no-store")
		hd.Set("X-Accel-Buffering", "no")
		h.w.WriteHeader(http.StatusOK)
	}
	_, _ = h.w.Write([]byte(" "))
	_ = h.rc.Flush()
}

func (h *holder) finish(status int, v any) {
	if !h.committed {
		if e, ok := v.(*Error); ok {
			writeErr(h.w, e)
			return
		}
		writeJSON(h.w, status, v)
		return
	}
	b, _ := json.Marshal(v)
	_, _ = h.w.Write(append(b, '\n'))
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
