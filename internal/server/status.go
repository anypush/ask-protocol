package server

import (
	"net/http"
	"strconv"
	"time"
)

var errUnknownMessage = newErr("not_found", "app_message_unknown", "This channel has no such message.")

// handleStatus is GET {status_url}[?wait=N] (section 8).
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	ch, ok, err := s.store.ChannelByToken(r.Context(), r.PathValue("token"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		writeErr(w, errUnknownChannel)
		return
	}
	var wait time.Duration
	if v := r.URL.Query().Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 900 {
			writeErr(w, newErr("validation", "app_message_wait", "wait is seconds, up to 900."))
			return
		}
		wait = time.Duration(n) * time.Second
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, errUnknownMessage)
		return
	}
	m, ok, err := s.store.Message(r.Context(), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok || m.ChannelID != ch.ID {
		writeErr(w, errUnknownMessage)
		return
	}
	if wait > 0 && m.Ask != nil && m.Ask.Status == "waiting" {
		if release, ok := s.hub.hold(ch.ID, s.cfg.HoldsPerChannel, s.cfg.HoldsTotal); ok {
			defer release()
			h := newHolder(w)
			// A status wait reports the ask as it is when it ends; unlike a send's Wait it applies no default.
			res, m2, err := s.waitAsk(r.Context(), h, id, time.Now().Add(wait))
			switch {
			case err != nil:
				h.finish(http.StatusInternalServerError, errInternal)
			case res == waitGone && r.Context().Err() != nil:
			case res == waitGone:
				h.finish(http.StatusNotFound, errUnknownMessage)
			default:
				h.finish(http.StatusOK, statusJSON(m2))
			}
			return
		}
	}
	writeJSON(w, http.StatusOK, statusJSON(m))
}
