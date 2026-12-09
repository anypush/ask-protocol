package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// The objects on the wire (spec sections 6 to 9 and 15).

// AskJSON is the ask object (section 9).
type AskJSON struct {
	Choices     []string   `json:"choices"`
	Reply       bool       `json:"reply"`
	Default     *string    `json:"default"`
	Sensitive   bool       `json:"sensitive"`
	ExpiresAt   time.Time  `json:"expires_at"`
	Status      string     `json:"status"`
	Answer      *string    `json:"answer"`
	AnsweredAt  *time.Time `json:"answered_at"`
	AnsweredVia *string    `json:"answered_via"`
	AnsweredBy  *string    `json:"answered_by,omitempty"`
}

// StatusJSON is what the status address answers (section 8), and the body of a callback (section 13).
type StatusJSON struct {
	ID          int64      `json:"id"`
	CreatedAt   time.Time  `json:"created_at"`
	Delivered   bool       `json:"delivered"`
	DeliveredAt *time.Time `json:"delivered_at"`
	Ask         *AskJSON   `json:"ask,omitempty"`
}

// SendJSON is the response to a send (section 6), and with Wait its outcome (section 7.2).
type SendJSON struct {
	ID              int64    `json:"id"`
	Duplicate       bool     `json:"duplicate"`
	StatusURL       string   `json:"status_url"`
	PriorityLowered bool     `json:"priority_lowered,omitempty"`
	Ask             *AskJSON `json:"ask,omitempty"`
}

// heldJSON is the outcome of a held send: answer and timed_out always present, answer null when there is none.
type heldJSON struct {
	ID              int64    `json:"id"`
	Duplicate       bool     `json:"duplicate"`
	StatusURL       string   `json:"status_url"`
	PriorityLowered bool     `json:"priority_lowered,omitempty"`
	Ask             *AskJSON `json:"ask"`
	Answer          *string  `json:"answer"`
	TimedOut        bool     `json:"timed_out"`
	Pending         bool     `json:"pending,omitempty"`
}

func timeOrNil(t *int64) *time.Time {
	if t == nil {
		return nil
	}
	v := ms(*t)
	return &v
}

func askJSON(a *AskRow) *AskJSON {
	if a == nil {
		return nil
	}
	return &AskJSON{
		Choices: a.Choices, Reply: a.Reply, Default: a.Default, Sensitive: a.Sensitive, ExpiresAt: ms(a.ExpiresAt),
		Status: a.Status, Answer: a.Answer, AnsweredAt: timeOrNil(a.AnsweredAt), AnsweredVia: a.AnsweredVia,
		AnsweredBy: a.AnsweredBy,
	}
}

func statusJSON(m Message) StatusJSON {
	return StatusJSON{ID: m.ID, CreatedAt: ms(m.CreatedAt), Delivered: m.DeliveredAt != nil,
		DeliveredAt: timeOrNil(m.DeliveredAt), Ask: askJSON(m.Ask)}
}

// Error is an error response (section 15).
type Error struct {
	Status     int    `json:"-"`
	Code       string `json:"code"`
	Kind       string `json:"kind"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable"`
	RetryAfter int    `json:"retry_after_seconds,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

var kindStatus = map[string]int{
	"validation": http.StatusUnprocessableEntity, "not_found": http.StatusNotFound, "conflict": http.StatusConflict,
	"forbidden": http.StatusForbidden, "rate_limited": http.StatusTooManyRequests, "unavailable": http.StatusServiceUnavailable,
	"too_large": http.StatusRequestEntityTooLarge, "unauthorized": http.StatusUnauthorized, "internal": http.StatusInternalServerError,
}

func newErr(kind, code, msg string) *Error {
	k := kind
	if kind == "too_large" {
		k = "validation"
	}
	if kind == "unauthorized" {
		k = "forbidden"
	}
	return &Error{Status: kindStatus[kind], Code: code, Kind: k, Message: msg,
		Retryable: kind == "rate_limited" || kind == "unavailable" || kind == "internal"}
}

var errInternal = newErr("internal", "internal", "Something went wrong on the server. Try again.")

func invalid(msg string) *Error { return newErr("validation", "app_message_invalid", msg) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func writeErr(w http.ResponseWriter, err error) {
	var e *Error
	if !errors.As(err, &e) {
		e = errInternal
	}
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
	}
	writeJSON(w, e.Status, e)
}
