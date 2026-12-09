package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/anypush/ask-protocol/internal/ask"
)

// answer records a person's answer to the ask of message id (section 10): via is "app" or "notification".
func (s *Server) answer(ctx context.Context, id int64, text, via string, by *string) (Message, error) {
	m, ok, err := s.store.Message(ctx, id)
	if err != nil {
		return m, err
	}
	if !ok || m.Ask == nil {
		return m, newErr("not_found", "app_ask_unknown", "There is no question here to answer.")
	}
	a := m.Ask
	got, ok := ask.Match(a.Choices, a.Reply, text)
	if !ok {
		msg := "The answer is one of the choices."
		switch {
		case a.Reply && len(a.Choices) > 0:
			msg = "The answer is one of the choices, or a reply of at most 1000 characters."
		case a.Reply:
			msg = "The answer is a reply of at most 1000 characters."
		}
		return m, newErr("validation", "app_answer_invalid", msg)
	}
	recorded, err := s.store.Answer(ctx, id, got, via, by)
	if err != nil {
		return m, err
	}
	if m, _, err = s.store.Message(ctx, id); err != nil {
		return m, err
	}
	if recorded {
		s.hub.changed(id)
		return m, nil
	}
	// The first answer wins (section 10.2): the same answer again succeeds and changes nothing.
	switch a = m.Ask; {
	case a.Status == "answered" && a.Answer != nil && strings.EqualFold(*a.Answer, got):
		return m, nil
	case a.Status == "answered":
		return m, newErr("conflict", "app_ask_answered", "This question was already answered.")
	case a.Status == "cancelled":
		return m, newErr("conflict", "app_ask_cancelled", "The sender took this question back.")
	}
	return m, newErr("conflict", "app_ask_expired", "This question is closed: its time ran out.")
}

// readAnswer reads an answer's body: JSON {"answer": "..."}, or the text itself.
func readAnswer(w http.ResponseWriter, r *http.Request) (string, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil {
		return "", newErr("validation", "app_answer_invalid", "An answer's body is at most 8 KiB.")
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "application/json" {
		var body struct {
			Answer string `json:"answer"`
		}
		if json.Unmarshal(raw, &body) != nil {
			return "", newErr("validation", "app_answer_invalid", "The body is not valid JSON.")
		}
		return body.Answer, nil
	}
	return string(raw), nil
}

// Capability answers one ask without signing in (section 10.3), bound to the person whose client it was given
// to: "<message id>.<person id>.<mac>".
func (s *Server) Capability(messageID, personID int64) string {
	ids := itoa(messageID) + "." + itoa(personID)
	return ids + "." + s.mac("answer", ids)
}

func (s *Server) mac(purpose, v string) string {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte(purpose + "\x00" + v))
	return b32.EncodeToString(m.Sum(nil))[:32]
}

func (s *Server) readCapability(c string) (messageID, personID int64, ok bool) {
	parts := strings.Split(c, ".")
	if len(parts) != 3 || !hmac.Equal([]byte(s.mac("answer", parts[0]+"."+parts[1])), []byte(parts[2])) {
		return 0, 0, false
	}
	mid, err1 := strconv.ParseInt(parts[0], 10, 64)
	pid, err2 := strconv.ParseInt(parts[1], 10, 64)
	return mid, pid, err1 == nil && err2 == nil
}

// handleCapabilityAnswer is POST /answers/{capability}: the answer a notification's button or reply field sends.
func (s *Server) handleCapabilityAnswer(w http.ResponseWriter, r *http.Request) {
	mid, pid, ok := s.readCapability(r.PathValue("capability"))
	person, known := s.store.PersonByID(r.Context(), pid)
	if !ok || !known {
		writeErr(w, newErr("not_found", "app_ask_unknown", "There is no question here to answer."))
		return
	}
	m, found, err := s.store.Message(r.Context(), mid)
	if err != nil {
		writeErr(w, err)
		return
	}
	if found && m.Ask != nil && m.Ask.Sensitive {
		writeErr(w, newErr("forbidden", "app_ask_sensitive", "This question is answered in the inbox, signed in."))
		return
	}
	text, err := readAnswer(w, r)
	if err != nil {
		writeErr(w, err)
		return
	}
	m, err = s.answer(r.Context(), mid, text, "notification", &person.Name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, askJSON(m.Ask))
}

// handleAPIAnswer is POST /api/messages/{id}/answer: an answer from a signed-in client.
func (s *Server) handleAPIAnswer(w http.ResponseWriter, r *http.Request) {
	p, ok := s.apiPerson(r)
	if !ok {
		writeErr(w, errSignIn)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, newErr("not_found", "app_ask_unknown", "There is no question here to answer."))
		return
	}
	text, err := readAnswer(w, r)
	if err != nil {
		writeErr(w, err)
		return
	}
	m, err := s.answer(r.Context(), id, text, "app", &p.Name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, askJSON(m.Ask))
}

var errSignIn = newErr("unauthorized", "unauthorized", "Sign in with your key: Authorization: Bearer <key>.")

// cancel takes back a waiting ask of a channel (section 12). It returns the ask's state when it was not waiting.
func (s *Server) cancel(ctx context.Context, id, channelID int64) (Message, bool, error) {
	ok, err := s.store.Cancel(ctx, id, channelID)
	if err != nil {
		return Message{}, false, err
	}
	if ok {
		s.hub.changed(id)
	}
	m, found, err := s.store.Message(ctx, id)
	if err == nil && !found {
		err = errors.New("message gone")
	}
	return m, ok, err
}
