package conform

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var plain = map[string]string{"Content-Type": "text/plain; charset=utf-8"}

func hdr(kv ...string) map[string]string {
	h := map[string]string{"Content-Type": "text/plain; charset=utf-8"}
	for i := 0; i+1 < len(kv); i += 2 {
		h[kv[i]] = kv[i+1]
	}
	return h
}

func jsonHdr(kv ...string) map[string]string {
	h := hdr(kv...)
	h["Content-Type"] = "application/json"
	return h
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// The checks, in the order they run. Names are section.what; -only takes prefixes.
var checks = []check{
	// Section 4: sending.
	{"send.plain", func(t *T) {
		id, r := t.sendOK(hdr("Title", "Conformance"), "A plain message.")
		if r.Status != http.StatusAccepted {
			t.Errorf("answered %d, want 202", r.Status)
		}
		if d, ok := r.JSON["duplicate"].(bool); !ok || d {
			t.Errorf("duplicate is %v, want false", r.JSON["duplicate"])
		}
		if su := str(r.JSON["status_url"]); !strings.HasSuffix(su, "/messages/"+strconv.FormatInt(id, 10)) {
			t.Errorf("status_url %q does not end in /messages/%d", su, id)
		}
		if _, ok := r.JSON["ask"]; ok {
			t.Errorf("a message that asks nothing has an ask: %s", short(r.Body))
		}
	}},
	{"send.json", func(t *T) {
		t.sendOK(jsonHdr(), mustJSON(map[string]any{"message": "A JSON message.", "title": "Conformance",
			"priority": "high", "url": "https://example.com/build/412"}))
	}},
	{"send.json-click", func(t *T) {
		t.sendOK(jsonHdr(), mustJSON(map[string]any{"message": "A JSON message with click.", "click": "https://example.com/"}))
	}},
	{"send.form", func(t *T) {
		ct, body := form(map[string]string{"message": "A form message.", "title": "Conformance", "priority": "low"})
		r := t.send(map[string]string{"Content-Type": ct}, body)
		if r.Status != http.StatusAccepted {
			t.Errorf("answered %d, want 202: %s", r.Status, short(r.Body))
		}
	}},
	{"send.form-without-message", func(t *T) {
		ct, body := form(map[string]string{"title": "No message"})
		t.wantErr(t.send(map[string]string{"Content-Type": ct}, body), 422, "app_message_invalid")
	}},
	{"send.priority-words", func(t *T) {
		for _, p := range []string{"low", "normal", "high"} {
			if r := t.send(hdr("X-Priority", p), []byte("Priority "+p+".")); r.Status != http.StatusAccepted {
				t.Errorf("X-Priority %s answered %d: %s", p, r.Status, short(r.Body))
			}
		}
	}},
	{"send.unknown-channel", func(t *T) {
		u := t.cfg.Channel[:strings.LastIndex(t.cfg.Channel, "/")+1] + randomToken()
		t.wantErr(t.do(http.MethodPost, u, plain, []byte("Nobody is here.")), 404, "app_channel_unknown")
	}},
	{"send.empty-message", func(t *T) {
		t.wantErr(t.send(plain, []byte("   ")), 422, "app_message_invalid")
	}},
	{"send.message-too-long", func(t *T) {
		t.wantErr(t.send(plain, []byte(strings.Repeat("é", 4097))), 422, "app_message_invalid")
		t.sendOK(plain, strings.Repeat("é", 4096))
	}},
	{"send.title-too-long", func(t *T) {
		t.wantErr(t.send(hdr("Title", strings.Repeat("t", 257)), []byte("Title too long.")), 422, "app_message_invalid")
	}},
	{"send.body-too-large", func(t *T) {
		t.wantErr(t.send(plain, bytes.Repeat([]byte("x"), 64<<10+1)), 413, "app_message_too_large")
	}},
	{"send.bad-json", func(t *T) {
		t.wantErr(t.send(jsonHdr(), []byte(`{"message": "unfinished`)), 422, "app_message_invalid")
	}},
	{"send.bad-priority", func(t *T) {
		t.wantErr(t.send(jsonHdr(), []byte(`{"message":"Bad priority.","priority":"whenever"}`)), 422, "app_message_invalid")
	}},
	{"send.bad-url", func(t *T) {
		t.wantErr(t.send(jsonHdr(), []byte(`{"message":"Bad link.","url":"ftp://example.com/file"}`)), 422, "app_message_invalid")
	}},

	// Section 5: asking.
	{"ask.headers", func(t *T) {
		before := time.Now()
		_, r := t.sendOK(hdr("Actions", "Deploy, Hold", "Default", "hold"), "Deploy build 412?")
		a := t.askOf(r)
		t.wantAsk(a, map[string]any{"choices": []string{"Deploy", "Hold"}, "reply": false, "default": "Hold",
			"sensitive": false, "status": "waiting", "answer": nil, "answered_at": nil, "answered_via": nil})
		if exp, ok := parseTime(a["expires_at"]); !ok || !near(exp.Sub(before), 24*time.Hour, 5*time.Minute) {
			t.Errorf("expires_at %v is not 24 hours away", a["expires_at"])
		}
	}},
	{"ask.x-prefixed-headers", func(t *T) {
		_, r := t.sendOK(hdr("X-Actions", "Yes;No", "X-Reply", "yes", "X-Expires", "2h", "X-Default", "No"), "Prefixed?")
		a := t.askOf(r)
		t.wantAsk(a, map[string]any{"choices": []string{"Yes", "No"}, "reply": true, "default": "No"})
	}},
	{"ask.choices-split", func(t *T) {
		_, r := t.sendOK(hdr("Actions", " One ,Two; Three ,, "), "Split?")
		t.wantAsk(t.askOf(r), map[string]any{"choices": []string{"One", "Two", "Three"}})
	}},
	{"ask.json", func(t *T) {
		before := time.Now()
		_, r := t.sendOK(jsonHdr(), mustJSON(map[string]any{"message": "JSON ask?", "actions": []string{"Approve", "Reject"},
			"ask": map[string]any{"reply": true, "sensitive": true, "expires": "2h", "default": "reject"}}))
		a := t.askOf(r)
		t.wantAsk(a, map[string]any{"choices": []string{"Approve", "Reject"}, "reply": true, "sensitive": true, "default": "Reject"})
		if exp, ok := parseTime(a["expires_at"]); !ok || !near(exp.Sub(before), 2*time.Hour, time.Minute) {
			t.Errorf("expires_at %v is not 2 hours away", a["expires_at"])
		}
	}},
	{"ask.json-choices-and-seconds", func(t *T) {
		before := time.Now()
		_, r := t.sendOK(jsonHdr(), mustJSON(map[string]any{"message": "Seconds?",
			"ask": map[string]any{"choices": []string{"A", "B"}, "expires": 3600}}))
		a := t.askOf(r)
		t.wantAsk(a, map[string]any{"choices": []string{"A", "B"}})
		if exp, ok := parseTime(a["expires_at"]); !ok || !near(exp.Sub(before), time.Hour, time.Minute) {
			t.Errorf("expires_at %v is not an hour away", a["expires_at"])
		}
	}},
	{"ask.reply-only", func(t *T) {
		_, r := t.sendOK(hdr("Reply", "yes"), "What should the release be called?")
		t.wantAsk(t.askOf(r), map[string]any{"choices": []string{}, "reply": true, "default": nil})
	}},
	{"ask.form", func(t *T) {
		ct, body := form(map[string]string{"message": "Form ask?", "actions": "Yes, No", "default": "No", "expires": "10m"})
		r := t.send(map[string]string{"Content-Type": ct}, body)
		if r.Status != http.StatusAccepted {
			t.Fatalf("answered %d: %s", r.Status, short(r.Body))
		}
		t.wantAsk(t.askOf(r), map[string]any{"choices": []string{"Yes", "No"}, "default": "No"})
	}},
	{"ask.refused", func(t *T) {
		for _, c := range []struct{ name, k, v string }{
			{"one choice", "Actions", "Only"},
			{"nine choices", "Actions", "1,2,3,4,5,6,7,8,9"},
			{"a choice of 33 characters", "Actions", "Yes, " + strings.Repeat("n", 33)},
			{"two equal choices", "Actions", "Yes, yes"},
			{"a reply that is not yes or no", "Reply", "maybe"},
		} {
			r := t.send(hdr(c.k, c.v), []byte("Refused?"))
			if r.Status != 422 || r.Code() != "app_message_invalid" {
				t.Errorf("%s: answered %d %q, want 422 app_message_invalid", c.name, r.Status, r.Code())
			}
		}
		t.sendOK(hdr("Actions", "1,2,3,4,5,6,7,8"), "Eight choices are allowed.")
		t.sendOK(hdr("Actions", "Yes, "+strings.Repeat("n", 32)), "A choice of 32 characters is allowed.")
	}},
	{"ask.refused-fields", func(t *T) {
		for _, c := range []struct{ name, k, v string }{
			{"a default that is not a choice", "Default", "Maybe"},
			{"a wait over 15 minutes", "Wait", "16m"},
			{"an expiry over 7 days", "Expires", "8d"},
			{"a duration that is not one", "Expires", "soon"},
		} {
			r := t.send(hdr("Actions", "Yes, No", c.k, c.v), []byte("Refused?"))
			if r.Status != 422 || r.Code() != "app_message_invalid" {
				t.Errorf("%s: answered %d %q, want 422 app_message_invalid", c.name, r.Status, r.Code())
			}
		}
		t.sendOK(hdr("Actions", "Yes, No", "Expires", "7d"), "Seven days are allowed.")
	}},
	{"ask.fields-need-an-ask", func(t *T) {
		for _, k := range []string{"Default", "Wait", "Sensitive", "Callback"} {
			v := map[string]string{"Default": "Yes", "Wait": "10s", "Sensitive": "yes", "Callback": "https://example.com/answers"}[k]
			r := t.send(hdr(k, v), []byte("No choices."))
			if r.Status != 422 || r.Code() != "app_message_invalid" {
				t.Errorf("%s without choices: answered %d %q, want 422 app_message_invalid", k, r.Status, r.Code())
			}
		}
		_, r := t.sendOK(hdr("Expires", "1h"), "Expires alone asks nothing.")
		if _, ok := r.JSON["ask"]; ok {
			t.Errorf("Expires alone made an ask")
		}
	}},
	{"ask.callback-refused", func(t *T) {
		bad := []string{"not an address", "https://user:pass@example.com/answers", "https://example.com/answers#part",
			"https://example.com/" + strings.Repeat("a", 2000)}
		if !t.cfg.SkipCallbackAddressChecks {
			bad = append(bad, "http://example.com/answers", "https://127.0.0.1/answers", "https://10.0.0.1/answers",
				"https://[::1]/answers", "https://169.254.169.254/latest")
		}
		for _, cb := range bad {
			r := t.send(hdr("Actions", "Yes, No", "Callback", cb), []byte("Bad callback?"))
			if r.Status != 422 || r.Code() != "app_message_invalid" {
				t.Errorf("Callback %.60s: answered %d %q, want 422 app_message_invalid", cb, r.Status, r.Code())
			}
		}
	}},
	{"ask.wait-raises-expires", func(t *T) {
		r := t.send(hdr("Actions", "Yes, No", "Wait", "4s", "Expires", "1s"), []byte("Wait longer than expiry?"))
		if r.Status != http.StatusOK {
			t.Fatalf("answered %d, want 200 after the wait: %s", r.Status, short(r.Body))
		}
		st := t.status(num(r.JSON["id"]), 0)
		created, ok1 := parseTime(st.JSON["created_at"])
		exp, ok2 := parseTime(t.askOf(r)["expires_at"])
		if !ok1 || !ok2 || !near(exp.Sub(created), 4*time.Second, 1500*time.Millisecond) {
			t.Errorf("expires_at is %v after created_at, want the 4 s wait", exp.Sub(created))
		}
	}},

	// Section 14: idempotency.
	{"idempotency.repeat", func(t *T) {
		key := "conform-" + nonce()
		id1, r1 := t.sendOK(hdr("Idempotency-Key", key, "Actions", "Yes, No"), "Once?")
		id2, r2 := t.sendOK(hdr("Idempotency-Key", key, "Actions", "Yes, No"), "Once?")
		if id1 != id2 {
			t.Errorf("the repeat made message %d, want %d", id2, id1)
		}
		if r1.JSON["duplicate"] != false || r2.JSON["duplicate"] != true {
			t.Errorf("duplicate is %v then %v, want false then true", r1.JSON["duplicate"], r2.JSON["duplicate"])
		}
		if obj(r2.JSON["ask"]) == nil {
			t.Errorf("the repeat has no ask")
		}
	}},
	{"idempotency.key-too-long", func(t *T) {
		t.wantErr(t.send(hdr("Idempotency-Key", strings.Repeat("k", 129)), []byte("Long key.")), 422, "app_message_invalid")
	}},

	// Section 8: the status address.
	{"status.read", func(t *T) {
		id, _ := t.sendOK(plain, "Status of a plain message.")
		r := t.status(id, 0)
		if r.Status != 200 {
			t.Fatalf("answered %d: %s", r.Status, short(r.Body))
		}
		if num(r.JSON["id"]) != id {
			t.Errorf("id is %v, want %d", r.JSON["id"], id)
		}
		if _, ok := parseTime(r.JSON["created_at"]); !ok {
			t.Errorf("created_at %v is not a time", r.JSON["created_at"])
		}
		if _, ok := r.JSON["delivered"].(bool); !ok {
			t.Errorf("delivered %v is not a boolean", r.JSON["delivered"])
		}
		if _, ok := r.JSON["delivered_at"]; !ok {
			t.Errorf("there is no delivered_at")
		}
		if _, ok := r.JSON["ask"]; ok {
			t.Errorf("a message that asks nothing has an ask")
		}
		id, _ = t.sendOK(hdr("Actions", "Yes, No"), "Status of an ask.")
		t.wantAsk(t.askOf(t.status(id, 0)), map[string]any{"status": "waiting", "choices": []string{"Yes", "No"}})
	}},
	{"status.unknown", func(t *T) {
		t.wantErr(t.status(9_000_000_000_000, 0), 404, "app_message_unknown")
		u := t.cfg.Channel[:strings.LastIndex(t.cfg.Channel, "/")+1] + randomToken() + "/messages/1"
		t.wantErr(t.do(http.MethodGet, u, nil, nil), 404, "app_channel_unknown")
	}},
	{"status.bad-wait", func(t *T) {
		id, _ := t.sendOK(hdr("Actions", "Yes, No"), "Bad wait?")
		base := t.cfg.Channel + "/messages/" + strconv.FormatInt(id, 10)
		for _, w := range []string{"901", "-1", "soon", "1.5"} {
			t.wantErr(t.do(http.MethodGet, base+"?wait="+url.QueryEscape(w), nil, nil), 422, "app_message_wait")
		}
	}},
	{"status.wait-without-ask", func(t *T) {
		id, _ := t.sendOK(plain, "Nothing to wait for.")
		if r := t.status(id, 30); r.Status != 200 || r.Took > 5*time.Second {
			t.Errorf("answered %d after %v, want 200 at once", r.Status, r.Took)
		}
	}},
	{"status.wait-applies-no-default", func(t *T) {
		id, _ := t.sendOK(hdr("Actions", "Yes, No", "Default", "No"), "Status wait?")
		r := t.status(id, 2)
		if r.Status != 200 || r.Took < 1500*time.Millisecond {
			t.Errorf("answered %d after %v, want 200 after 2 s", r.Status, r.Took)
		}
		t.wantAsk(t.askOf(r), map[string]any{"status": "waiting", "answer": nil})
	}},

	// Section 7: holding the send open.
	{"wait.ran-out-without-default", func(t *T) {
		r := t.send(hdr("Actions", "Yes, No", "Wait", "3s"), []byte("Nobody answers?"))
		if r.Status != 200 {
			t.Fatalf("answered %d, want 200: %s", r.Status, short(r.Body))
		}
		if r.Took < 2500*time.Millisecond {
			t.Errorf("answered after %v, want 3 s", r.Took)
		}
		if r.JSON["timed_out"] != true || r.JSON["answer"] != nil {
			t.Errorf("timed_out %v answer %v, want true and null", r.JSON["timed_out"], r.JSON["answer"])
		}
		t.wantAsk(t.askOf(r), map[string]any{"status": "waiting"})
		t.wantAsk(t.askOf(t.status(num(r.JSON["id"]), 0)), map[string]any{"status": "waiting"})
	}},
	{"wait.ran-out-with-default", func(t *T) {
		r := t.send(hdr("Actions", "Deploy, Hold", "Default", "hold", "Wait", "3s"), []byte("Deploy?"))
		if r.Status != 200 {
			t.Fatalf("answered %d, want 200: %s", r.Status, short(r.Body))
		}
		if r.JSON["timed_out"] != true || r.JSON["answer"] != "Hold" {
			t.Errorf("timed_out %v answer %v, want true and Hold", r.JSON["timed_out"], r.JSON["answer"])
		}
		t.wantAsk(t.askOf(r), map[string]any{"status": "expired", "answer": "Hold", "answered_via": "default"})
		st := t.askOf(t.status(num(r.JSON["id"]), 0))
		t.wantAsk(st, map[string]any{"status": "expired", "answer": "Hold", "answered_via": "default"})
		if _, ok := parseTime(st["answered_at"]); !ok {
			t.Errorf("answered_at %v is not a time", st["answered_at"])
		}
		if t.cfg.Answer != nil {
			got := t.answer(num(r.JSON["id"]), "Deploy")
			if str(got["code"]) != "app_ask_expired" {
				t.Errorf("an answer after the default answered %s, want app_ask_expired", short([]byte(mustJSON(got))))
			}
		}
	}},
	{"wait.beat", func(t *T) {
		secs := int(t.cfg.BeatWait.Seconds())
		r := t.send(hdr("Actions", "Yes, No", "Wait", strconv.Itoa(secs)), []byte("Held past a beat?"))
		if r.Status != 200 {
			t.Fatalf("answered %d, want 200: %s", r.Status, short(r.Body))
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			t.Errorf("Content-Type is %q", r.Header.Get("Content-Type"))
		}
		if len(r.Body) == 0 || r.Body[0] != ' ' {
			t.Errorf("the body does not start with a space: %q", short(r.Body))
		}
		if r.JSON == nil || r.JSON["timed_out"] != true {
			t.Errorf("the outcome after the spaces is %s", short(r.Body))
		}
	}},

	// Section 10: answering.
	{"answer.choice", func(t *T) {
		id, _ := t.sendOK(hdr("Actions", "Deploy, Hold"), "Deploy build 413?")
		got := t.answer(id, "deploy")
		if c := str(got["code"]); c != "" {
			t.Fatalf("the answer was refused: %s", short([]byte(mustJSON(got))))
		}
		a := t.askOf(t.status(id, 0))
		t.wantAsk(a, map[string]any{"status": "answered", "answer": "Deploy"})
		if v := str(a["answered_via"]); v != "app" && v != "notification" {
			t.Errorf("answered_via is %q, want app or notification", v)
		}
		if _, ok := parseTime(a["answered_at"]); !ok {
			t.Errorf("answered_at %v is not a time", a["answered_at"])
		}
		if got := t.answer(id, "DEPLOY"); str(got["code"]) != "" {
			t.Errorf("the same answer again was refused: %s", short([]byte(mustJSON(got))))
		}
		if got := t.answer(id, "Hold"); str(got["code"]) != "app_ask_answered" {
			t.Errorf("a second, different answer answered %s, want app_ask_answered", short([]byte(mustJSON(got))))
		}
		t.wantAsk(t.askOf(t.status(id, 0)), map[string]any{"answer": "Deploy"})
	}},
	{"answer.invalid", func(t *T) {
		id, _ := t.sendOK(hdr("Actions", "Yes, No"), "Yes or no?")
		if got := t.answer(id, "Maybe"); str(got["code"]) != "app_answer_invalid" {
			t.Errorf("an answer that is no choice answered %s, want app_answer_invalid", short([]byte(mustJSON(got))))
		}
		t.wantAsk(t.askOf(t.status(id, 0)), map[string]any{"status": "waiting"})
	}},
	{"answer.reply", func(t *T) {
		id, _ := t.sendOK(hdr("Actions", "Ship it, Wait", "Reply", "yes"), "Ship, or say why not?")
		if got := t.answer(id, strings.Repeat("r", 1001)); str(got["code"]) != "app_answer_invalid" {
			t.Errorf("a reply of 1001 characters answered %s, want app_answer_invalid", short([]byte(mustJSON(got))))
		}
		got := t.answer(id, "  Not before the demo.  ")
		if c := str(got["code"]); c != "" {
			t.Fatalf("the reply was refused: %s", short([]byte(mustJSON(got))))
		}
		t.wantAsk(t.askOf(t.status(id, 0)), map[string]any{"status": "answered", "answer": "Not before the demo."})
	}},
	{"answer.unknown", func(t *T) {
		id, _ := t.sendOK(plain, "Nothing asked.")
		if got := t.answer(id, "Yes"); str(got["code"]) != "app_ask_unknown" {
			t.Errorf("an answer to a message that asks nothing answered %s, want app_ask_unknown", short([]byte(mustJSON(got))))
		}
	}},
	{"answer.while-held", func(t *T) {
		if t.cfg.Answer == nil {
			t.Skip("no way to answer: give an answer command")
		}
		key := "conform-" + nonce()
		h := hdr("Actions", "Yes, No", "Idempotency-Key", key)
		id, _ := t.sendOK(h, "Answered while the sender waits?")
		go func() {
			time.Sleep(2 * time.Second)
			t.cfg.Answer(t.ctx, id, "yes")
		}()
		h["Wait"] = "30s"
		r := t.send(h, []byte("Answered while the sender waits?"))
		if r.Status != 200 || r.Took > 20*time.Second {
			t.Errorf("answered %d after %v, want 200 soon after the answer", r.Status, r.Took)
		}
		if num(r.JSON["id"]) != id || r.JSON["duplicate"] != true {
			t.Errorf("the repeat is message %v duplicate %v, want %d and true", r.JSON["id"], r.JSON["duplicate"], id)
		}
		if r.JSON["answer"] != "Yes" || r.JSON["timed_out"] != false {
			t.Errorf("answer %v timed_out %v, want Yes and false", r.JSON["answer"], r.JSON["timed_out"])
		}
	}},
	{"answer.while-status-waits", func(t *T) {
		if t.cfg.Answer == nil {
			t.Skip("no way to answer: give an answer command")
		}
		id, _ := t.sendOK(hdr("Actions", "Yes, No"), "Answered while the status waits?")
		go func() {
			time.Sleep(2 * time.Second)
			t.cfg.Answer(t.ctx, id, "No")
		}()
		r := t.status(id, 30)
		if r.Status != 200 || r.Took > 20*time.Second {
			t.Errorf("answered %d after %v, want 200 soon after the answer", r.Status, r.Took)
		}
		t.wantAsk(t.askOf(r), map[string]any{"status": "answered", "answer": "No"})
	}},

	// Section 13: the callback.
	{"callback.answered", func(t *T) {
		cb := t.callback()
		n := nonce()
		id, _ := t.sendOK(hdr("Actions", "Yes, No", "Callback", cb+"/cb/"+n), "Tell me by callback?")
		t.answer(id, "Yes")
		hits := t.r.cb.await(t.ctx, n, 1, 60*time.Second)
		if len(hits) == 0 {
			t.Fatalf("no callback within 60 s")
		}
		t.checkCallback(hits[0], id, "answered")
	}},
	{"callback.retried", func(t *T) {
		cb := t.callback()
		n := nonce()
		t.r.cb.failFirst(n, 1)
		r := t.send(hdr("Actions", "Yes, No", "Default", "No", "Wait", "1s", "Callback", cb+"/cb/"+n), []byte("Retry the callback?"))
		if r.Status != 200 {
			t.Fatalf("answered %d: %s", r.Status, short(r.Body))
		}
		id := num(r.JSON["id"])
		hits := t.r.cb.await(t.ctx, n, 2, 90*time.Second)
		if len(hits) < 2 {
			t.Fatalf("%d attempts within 90 s, want a second after a 500", len(hits))
		}
		t.checkCallback(hits[1], id, "expired")
		if hits[0].header.Get("webhook-id") != hits[1].header.Get("webhook-id") {
			t.Errorf("the attempts carry different webhook-ids: %q and %q", hits[0].header.Get("webhook-id"), hits[1].header.Get("webhook-id"))
		}
	}},
}

// slowChecks wait on the server's own clock, beside the rest.
var slowChecks = []check{
	{"expiry.default", func(t *T) { t.expire(true) }},
	{"expiry.no-default", func(t *T) { t.expire(false) }},
}

func (t *T) expire(withDefault bool) {
	if t.cfg.ExpiryBudget < 0 {
		t.Skip("expiry checks are off")
	}
	h := hdr("Actions", "Yes, No", "Expires", "1s")
	if withDefault {
		h["Default"] = "No"
	}
	id, _ := t.sendOK(h, "Expire on its own?")
	deadline := time.Now().Add(t.cfg.ExpiryBudget)
	var a map[string]any
	for time.Now().Before(deadline) {
		w := int(time.Until(deadline).Seconds())
		a = t.askOf(t.status(id, min(max(w, 1), 120)))
		if a["status"] != "waiting" {
			break
		}
		time.Sleep(time.Second)
	}
	if withDefault {
		t.wantAsk(a, map[string]any{"status": "expired", "answer": "No", "answered_via": "default"})
	} else {
		t.wantAsk(a, map[string]any{"status": "expired", "answer": nil, "answered_via": nil})
	}
	if _, ok := parseTime(a["answered_at"]); !ok {
		t.Errorf("answered_at %v is not a time", a["answered_at"])
	}
	if t.cfg.Answer != nil {
		if got := t.answer(id, "Yes"); str(got["code"]) != "app_ask_expired" {
			t.Errorf("an answer after expiry answered %s, want app_ask_expired", short([]byte(mustJSON(got))))
		}
	}
}

func (t *T) callback() string {
	if t.r.cb == nil {
		t.Skip("no callback receiver: give -callback-listen and -callback-url")
	}
	return strings.TrimRight(t.cfg.CallbackURL, "/")
}

func (t *T) checkCallback(h hit, id int64, status string) {
	if want := "ask_" + strconv.FormatInt(id, 10); h.header.Get("webhook-id") != want {
		t.Errorf("webhook-id is %q, want %q", h.header.Get("webhook-id"), want)
	}
	ts, err := strconv.ParseInt(h.header.Get("webhook-timestamp"), 10, 64)
	if err != nil || time.Since(time.Unix(ts, 0)).Abs() > 5*time.Minute {
		t.Errorf("webhook-timestamp %q is not now", h.header.Get("webhook-timestamp"))
	}
	if !strings.HasPrefix(h.header.Get("Content-Type"), "application/json") {
		t.Errorf("Content-Type is %q", h.header.Get("Content-Type"))
	}
	if !verify(t.r.token, h.header, h.body) {
		t.Errorf("the signature does not verify with the channel token")
	}
	var body map[string]any
	if json.Unmarshal(h.body, &body) != nil {
		t.Fatalf("the body is not JSON: %s", short(h.body))
	}
	if num(body["id"]) != id {
		t.Errorf("the body's id is %v, want %d", body["id"], id)
	}
	a := obj(body["ask"])
	if a == nil || a["status"] != status {
		t.Errorf("the body's ask is %s, want status %s", short([]byte(mustJSON(a))), status)
	}
	st := t.status(id, 0)
	if !same(obj(st.JSON["ask"]), a) {
		t.Errorf("the body's ask differs from the status address's: %s", short(h.body))
	}
}

// mcp calls the MCP binding.
type mcpClient struct {
	t       *T
	version string
	seq     int
}

func (t *T) mcp() *mcpClient {
	if t.cfg.MCPURL == "" {
		t.Skip("no MCP: give -mcp-url and ASK_MCP_TOKEN")
	}
	c := &mcpClient{t: t}
	res := c.call("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "askconform", "version": "1.0.0"}})
	c.version = str(res["protocolVersion"])
	c.notify("notifications/initialized")
	return c
}

func (c *mcpClient) post(body any) (int, map[string]any) {
	h := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream",
		"Authorization": "Bearer " + c.t.cfg.MCPToken}
	if c.version != "" {
		h["MCP-Protocol-Version"] = c.version
	}
	r := c.t.do(http.MethodPost, c.t.cfg.MCPURL, h, []byte(mustJSON(body)))
	raw := r.Body
	if strings.HasPrefix(r.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(bytes.NewReader(r.Body))
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
				raw = []byte(strings.TrimSpace(d))
			}
		}
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return r.Status, out
}

func (c *mcpClient) notify(method string) {
	if st, _ := c.post(map[string]any{"jsonrpc": "2.0", "method": method}); st != 202 && st != 200 && st != 204 {
		c.t.Errorf("the notification %s answered %d, want 202", method, st)
	}
}

// call makes a request and returns its result, failing on a JSON-RPC error.
func (c *mcpClient) call(method string, params any) map[string]any {
	res, rpcErr := c.request(method, params)
	if rpcErr != nil {
		c.t.Fatalf("%s: error %s", method, mustJSON(rpcErr))
	}
	return res
}

func (c *mcpClient) request(method string, params any) (map[string]any, map[string]any) {
	c.seq++
	st, out := c.post(map[string]any{"jsonrpc": "2.0", "id": c.seq, "method": method, "params": params})
	if out == nil {
		c.t.Fatalf("%s answered %d without JSON", method, st)
	}
	if e := obj(out["error"]); e != nil {
		return nil, e
	}
	return obj(out["result"]), nil
}

// tool calls a tool; it returns the structured result, or the error text when the tool failed.
func (c *mcpClient) tool(name string, args map[string]any) (map[string]any, string) {
	res := c.call("tools/call", map[string]any{"name": name, "arguments": args})
	text := ""
	for _, item := range res["content"].([]any) {
		if s := str(obj(item)["text"]); s != "" {
			text = s
		}
	}
	if res["isError"] == true {
		return nil, text
	}
	if sc := obj(res["structuredContent"]); sc != nil {
		return sc, ""
	}
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil {
		c.t.Fatalf("%s returned no structured result: %s", name, text)
	}
	return out, ""
}

func init() {
	checks = append(checks, mcpChecks...)
}

var mcpChecks = []check{
	{"mcp.initialize", func(t *T) {
		c := &mcpClient{t: t}
		if t.cfg.MCPURL == "" {
			t.Skip("no MCP: give -mcp-url and ASK_MCP_TOKEN")
		}
		res := c.call("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "askconform", "version": "1.0.0"}})
		if str(res["protocolVersion"]) == "" {
			t.Errorf("no protocolVersion: %s", mustJSON(res))
		}
		if obj(obj(res["capabilities"])["tools"]) == nil {
			t.Errorf("capabilities has no tools: %s", mustJSON(res["capabilities"]))
		}
		if str(obj(res["serverInfo"])["name"]) == "" {
			t.Errorf("serverInfo has no name")
		}
	}},
	{"mcp.tools", func(t *T) {
		c := t.mcp()
		res := c.call("tools/list", map[string]any{})
		names := map[string]map[string]any{}
		for _, tl := range res["tools"].([]any) {
			names[str(obj(tl)["name"])] = obj(tl)
		}
		for _, n := range []string{"ask", "cancel_ask", "get_answer", "notify"} {
			tl := names[n]
			if tl == nil {
				t.Errorf("there is no tool %s", n)
				continue
			}
			if obj(tl["inputSchema"]) == nil {
				t.Errorf("%s has no inputSchema", n)
			}
		}
		props := obj(obj(names["ask"]["inputSchema"])["properties"])
		for _, p := range []string{"question", "title", "choices", "reply", "default", "expires", "sensitive", "wait_seconds"} {
			if props[p] == nil {
				t.Errorf("ask has no argument %s", p)
			}
		}
		if _, e := c.request("tools/call", map[string]any{"name": "no_such_tool", "arguments": map[string]any{}}); e == nil {
			t.Errorf("an unknown tool was called")
		}
	}},
	{"mcp.notify", func(t *T) {
		c := t.mcp()
		res, errText := c.tool("notify", map[string]any{"message": "A message from the MCP check.", "title": "Conformance", "priority": "low"})
		if errText != "" || num(res["id"]) <= 0 {
			t.Errorf("notify: %s %s", mustJSON(res), errText)
		}
		if _, errText := c.tool("notify", map[string]any{"message": "x", "colour": "red"}); errText == "" {
			t.Errorf("an unknown argument was taken")
		}
		if _, errText := c.tool("notify", map[string]any{"message": 42}); errText == "" {
			t.Errorf("a number for message was taken")
		}
	}},
	{"mcp.ask-default", func(t *T) {
		c := t.mcp()
		res, errText := c.tool("ask", map[string]any{"question": "Deploy? (conformance)", "choices": []string{"Deploy", "Hold"},
			"default": "hold", "wait_seconds": 2})
		if errText != "" {
			t.Fatalf("ask: %s", errText)
		}
		id := num(res["id"])
		if res["status"] != "expired" || res["answer"] != "Hold" || res["timed_out"] != true {
			t.Errorf("ask after its wait: %s, want expired, Hold, timed_out", mustJSON(res))
		}
		got, errText := c.tool("get_answer", map[string]any{"id": id})
		if errText != "" || got["status"] != "expired" || got["answered_via"] != "default" || got["answer"] != "Hold" {
			t.Errorf("get_answer: %s %s", mustJSON(got), errText)
		}
		if _, errText := c.tool("cancel_ask", map[string]any{"id": id}); errText == "" {
			t.Errorf("an expired ask was cancelled")
		}
	}},
	{"mcp.ask-refused", func(t *T) {
		c := t.mcp()
		if _, errText := c.tool("ask", map[string]any{"question": "No choices?"}); errText == "" {
			t.Errorf("an ask without choices or reply was taken")
		}
		if _, errText := c.tool("ask", map[string]any{"question": "Wait?", "choices": []string{"A", "B"}, "wait_seconds": 51}); errText == "" {
			t.Errorf("wait_seconds 51 was taken")
		}
		res, _ := c.tool("notify", map[string]any{"message": "Not a question."})
		if _, errText := c.tool("get_answer", map[string]any{"id": num(res["id"])}); errText == "" {
			t.Errorf("get_answer read a message that asks nothing")
		}
	}},
	{"mcp.cancel", func(t *T) {
		c := t.mcp()
		res, errText := c.tool("ask", map[string]any{"question": "Cancel me? (conformance)", "choices": []string{"Yes", "No"}, "reply": true})
		if errText != "" {
			t.Fatalf("ask: %s", errText)
		}
		id := num(res["id"])
		if res["status"] != "waiting" || res["timed_out"] != false {
			t.Errorf("ask without a wait: %s", mustJSON(res))
		}
		got, errText := c.tool("cancel_ask", map[string]any{"id": id})
		if errText != "" || got["status"] != "cancelled" {
			t.Errorf("cancel_ask: %s %s", mustJSON(got), errText)
		}
		if _, errText := c.tool("cancel_ask", map[string]any{"id": id}); errText == "" {
			t.Errorf("a cancelled ask was cancelled again")
		}
		got, _ = c.tool("get_answer", map[string]any{"id": id})
		if got["status"] != "cancelled" || got["answer"] != nil {
			t.Errorf("get_answer after cancel_ask: %s", mustJSON(got))
		}
		if t.cfg.Answer != nil {
			if a := t.answer(id, "Yes"); str(a["code"]) != "app_ask_cancelled" {
				t.Errorf("an answer after cancel_ask answered %s, want app_ask_cancelled", mustJSON(a))
			}
		}
	}},
	{"mcp.answered", func(t *T) {
		c := t.mcp()
		if t.cfg.Answer == nil {
			t.Skip("no way to answer: give an answer command")
		}
		res, errText := c.tool("ask", map[string]any{"question": "Answered? (conformance)", "choices": []string{"Yes", "No"}})
		if errText != "" {
			t.Fatalf("ask: %s", errText)
		}
		id := num(res["id"])
		go func() {
			time.Sleep(2 * time.Second)
			t.cfg.Answer(t.ctx, id, "no")
		}()
		got, errText := c.tool("get_answer", map[string]any{"id": id, "wait_seconds": 20})
		if errText != "" || got["status"] != "answered" || got["answer"] != "No" {
			t.Errorf("get_answer while answered: %s %s", mustJSON(got), errText)
		}
		if _, errText := c.tool("cancel_ask", map[string]any{"id": id}); errText == "" {
			t.Errorf("an answered ask was cancelled")
		}
	}},
}

