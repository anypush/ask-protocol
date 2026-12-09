package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/anypush/ask-protocol/internal/ask"
)

// The MCP binding (spec section 16): stateless Streamable HTTP at /mcp, one JSON-RPC request per POST, answered
// as JSON. The bearer token is the channel's token, so the agent acts as that channel.

var mcpVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

const mcpInstructions = "This server reaches a person through one channel. notify sends a message. ask asks a question, " +
	"with choices or a written reply, and can wait up to 50 seconds for the answer; get_answer reads or waits for it " +
	"later, and cancel_ask takes the question back."

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (s *Server) handleMCPGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Allow", "POST")
	http.Error(w, "This MCP server is stateless: POST one request at a time.", http.StatusMethodNotAllowed)
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if o := r.Header.Get("Origin"); o != "" {
		if u, err := url.Parse(o); err != nil || u.Host != r.Host {
			http.Error(w, "This origin may not call this server.", http.StatusForbidden)
			return
		}
	}
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ch, ok, err := s.store.ChannelByToken(r.Context(), strings.TrimSpace(tok))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", error_description="Use the channel's token as the bearer token."`)
		writeErr(w, newErr("unauthorized", "unauthorized", "Use the channel's token as the bearer token."))
		return
	}
	raw, err := readLimited(w, r, 256<<10)
	if err != nil {
		writeRPC(w, http.StatusRequestEntityTooLarge, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &rpcError{-32600, "The request is too large."}})
		return
	}
	if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] == '[' {
		writeRPC(w, http.StatusBadRequest, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &rpcError{-32600, "Batches are not supported: send one request per POST."}})
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		writeRPC(w, http.StatusBadRequest, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
			Error: &rpcError{-32700, "The body is not a JSON-RPC 2.0 request."}})
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" { // a notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := mcpVersions[0]
		if slices.Contains(mcpVersions, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		resp.Result = map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "askd", "title": "Ask reference server", "version": Version},
			"instructions": mcpInstructions}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": mcpTools}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcError{-32602, "The params are not a tool call."}
			break
		}
		tool, ok := mcpToolByName[p.Name]
		if !ok {
			resp.Error = &rpcError{-32602, "no such tool: " + p.Name}
			break
		}
		resp.Result = s.callTool(r.Context(), ch, tool, p.Arguments)
	default:
		resp.Error = &rpcError{-32601, "Method not found: " + req.Method}
	}
	writeRPC(w, http.StatusOK, resp)
}

func readLimited(w http.ResponseWriter, r *http.Request, n int64) ([]byte, error) {
	var b bytes.Buffer
	_, err := b.ReadFrom(http.MaxBytesReader(w, r.Body, n))
	return b.Bytes(), err
}

func writeRPC(w http.ResponseWriter, status int, v rpcResponse) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// mcpTool is one tool, with what its arguments are.
type mcpTool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations"`
	args        map[string]string // name -> "string", "boolean", "integer", "array"
	required    []string
}

func prop(typ, desc string, extra ...any) map[string]any {
	p := map[string]any{"type": typ, "description": desc}
	for i := 0; i+1 < len(extra); i += 2 {
		p[extra[i].(string)] = extra[i+1]
	}
	return p
}

func tool(name, title, desc string, readOnly bool, required []string, props map[string]map[string]any) mcpTool {
	args := map[string]string{}
	pm := map[string]any{}
	for k, v := range props {
		args[k] = v["type"].(string)
		pm[k] = v
	}
	return mcpTool{Name: name, Title: title, Description: desc,
		InputSchema: map[string]any{"type": "object", "properties": pm, "required": required, "additionalProperties": false},
		Annotations: map[string]any{"title": title, "readOnlyHint": readOnly, "destructiveHint": false,
			"idempotentHint": readOnly, "openWorldHint": false},
		args: args, required: required}
}

var mcpTools = []mcpTool{
	tool("ask", "Ask the person", "Ask the person a question on their phone: 2 to 8 choices, a written reply, or both. "+
		"Waits up to wait_seconds for the answer; get_answer reads it later.", false, []string{"question"},
		map[string]map[string]any{
			"question":     prop("string", "The question, at most 4096 characters."),
			"title":        prop("string", "A short title above the question."),
			"choices":      prop("array", "2 to 8 answers to tap, each at most 32 characters.", "items", map[string]any{"type": "string", "maxLength": 32}, "minItems", 2, "maxItems", 8),
			"reply":        prop("boolean", "Whether the person may write an answer."),
			"default":      prop("string", "One of the choices: the answer if nobody answers in time. Choose the safe one."),
			"expires":      prop("string", "How long the question stays open, such as 10m or 2h; at most 7d. Default 24h."),
			"sensitive":    prop("boolean", "Answered only in the person's inbox, signed in, never from a notification."),
			"wait_seconds": prop("integer", "How long to wait for the answer in this call, 0 to 50.", "minimum", 0, "maximum", 50),
		}),
	tool("cancel_ask", "Take a question back", "Take back a question nobody answered yet.", false, []string{"id"},
		map[string]map[string]any{"id": prop("integer", "The id ask returned.")}),
	tool("get_answer", "Read the answer", "Read the answer to a question this agent asked, waiting up to wait_seconds for it.",
		true, []string{"id"}, map[string]map[string]any{
			"id":           prop("integer", "The id ask returned."),
			"wait_seconds": prop("integer", "How long to wait while nobody answered, 0 to 50.", "minimum", 0, "maximum", 50),
		}),
	tool("notify", "Send a message", "Send the person a message. To ask something, use ask.", false, []string{"message"},
		map[string]map[string]any{
			"message":  prop("string", "The text, at most 4096 characters."),
			"title":    prop("string", "A short title above the text."),
			"priority": prop("string", "How it is delivered.", "enum", []string{"low", "normal", "high"}),
			"link":     prop("string", "An http or https address the message opens."),
		}),
}

var mcpToolByName = func() map[string]mcpTool {
	m := map[string]mcpTool{}
	for _, t := range mcpTools {
		m[t.Name] = t
	}
	return m
}()

// toolArgs are a call's arguments, checked against the tool.
type toolArgs map[string]json.RawMessage

func (a toolArgs) str(k string) string {
	var s string
	_ = json.Unmarshal(a[k], &s)
	return s
}

func (a toolArgs) boolean(k string) bool {
	var b bool
	_ = json.Unmarshal(a[k], &b)
	return b
}

func (a toolArgs) integer(k string) int64 {
	var n int64
	_ = json.Unmarshal(a[k], &n)
	return n
}

func (a toolArgs) strings(k string) []string {
	var v []string
	_ = json.Unmarshal(a[k], &v)
	return v
}

func checkArgs(t mcpTool, raw json.RawMessage) (toolArgs, error) {
	args := toolArgs{}
	if len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, errors.New("The arguments are an object.")
		}
	}
	names := make([]string, 0, len(args))
	for k := range args {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		typ, ok := t.args[k]
		if !ok {
			return nil, fmt.Errorf("Unknown argument: %s.", k)
		}
		v := args[k]
		if string(v) == "null" {
			delete(args, k)
			continue
		}
		var good bool
		switch typ {
		case "string":
			var s string
			good = json.Unmarshal(v, &s) == nil
		case "boolean":
			var b bool
			good = json.Unmarshal(v, &b) == nil
		case "integer":
			var n int64
			good = json.Unmarshal(v, &n) == nil
		case "array":
			var a []string
			good = json.Unmarshal(v, &a) == nil
		}
		if !good {
			return nil, fmt.Errorf("The argument %s has the wrong type.", k)
		}
	}
	for _, k := range t.required {
		if _, ok := args[k]; !ok {
			return nil, fmt.Errorf("The argument %s is required.", k)
		}
	}
	return args, nil
}

func toolResult(v any) map[string]any {
	b, _ := json.Marshal(v)
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": string(b)}}, "structuredContent": v}
}

func toolError(msg string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": msg}}, "isError": true}
}

// toolErrText is an error as an agent reads it: the field names of the tool, not of HTTP.
func toolErrText(err error) string {
	var e *Error
	if !errors.As(err, &e) {
		return "Something went wrong on the server. Try again."
	}
	msg := e.Message
	for from, to := range map[string]string{"The message ": "The question ", "The url ": "The link ", "The actions ": "The choices "} {
		msg = strings.Replace(msg, from, to, 1)
	}
	if e.RetryAfter > 0 {
		msg += " Try again in " + strconv.Itoa(e.RetryAfter) + " seconds."
	}
	return msg
}

func (s *Server) callTool(ctx context.Context, ch Channel, t mcpTool, raw json.RawMessage) map[string]any {
	args, err := checkArgs(t, raw)
	if err != nil {
		return toolError(err.Error())
	}
	if _, ok := args["wait_seconds"]; ok {
		if n := args.integer("wait_seconds"); n < 0 || n > 50 {
			return toolError("wait_seconds is 0 to 50.")
		}
	}
	switch t.Name {
	case "notify":
		return s.toolNotify(ctx, ch, args)
	case "ask":
		return s.toolAsk(ctx, ch, args)
	case "get_answer":
		return s.toolGetAnswer(ctx, ch, args)
	case "cancel_ask":
		return s.toolCancel(ctx, ch, args)
	}
	return toolError("no such tool: " + t.Name)
}

func (s *Server) mcpSend(ctx context.Context, ch Channel, in sendInput, a *ask.Ask) (int64, error) {
	if err := in.check(); err != nil {
		return 0, err
	}
	if after, ok := s.rate.allow(ch.ID, s.cfg.RatePerMinute); !ok {
		e := newErr("rate_limited", "app_channel_rate_limited", "This channel sends too many messages.")
		e.RetryAfter = after
		return 0, e
	}
	nm := NewMessage{ChannelID: ch.ID, Title: in.title, Body: in.message, Priority: in.priority, URL: in.url}
	if a != nil {
		nm.IsAsk, nm.Choices, nm.Reply, nm.Default, nm.Sensitive, nm.Expires = true, a.Choices, a.Reply, a.Default, a.Sensitive, a.Expires
	}
	id, _, err := s.store.Insert(ctx, nm)
	if err == nil {
		s.hub.publish(Event{Kind: "message", MessageID: id})
	}
	return id, err
}

func (s *Server) toolNotify(ctx context.Context, ch Channel, args toolArgs) map[string]any {
	id, err := s.mcpSend(ctx, ch, sendInput{message: args.str("message"), title: args.str("title"),
		priority: args.str("priority"), url: args.str("link")}, nil)
	if err != nil {
		return toolError(toolErrText(err))
	}
	return toolResult(map[string]any{"id": id})
}

func (s *Server) toolAsk(ctx context.Context, ch Channel, args toolArgs) map[string]any {
	choices := args.strings("choices")
	if len(choices) == 0 && !args.boolean("reply") {
		return toolError("An ask needs choices (2 to 8) or reply: true. To send a message without a question, use notify.")
	}
	wait := args.integer("wait_seconds")
	f := ask.Fields{Choices: choices, Default: args.str("default"), Expires: args.str("expires")}
	if args.boolean("reply") {
		f.Reply = "yes"
	}
	if args.boolean("sensitive") {
		f.Sensitive = "yes"
	}
	if wait > 0 {
		f.Wait = strconv.FormatInt(wait, 10)
	}
	a, err := ask.Read(f, s.askOpts)
	if err != nil {
		return toolError(toolErrText(fieldErr(err)))
	}
	id, err := s.mcpSend(ctx, ch, sendInput{message: args.str("question"), title: args.str("title")}, a)
	if err != nil {
		return toolError(toolErrText(err))
	}
	out := map[string]any{"id": id, "status": "waiting", "answer": nil, "timed_out": false}
	if wait == 0 {
		return toolResult(out)
	}
	release, ok := s.hub.hold(ch.ID, s.cfg.HoldsPerChannel, s.cfg.HoldsTotal)
	if !ok {
		return toolResult(out)
	}
	defer release()
	res, m, err := s.waitAsk(ctx, nil, id, time.Now().Add(time.Duration(wait)*time.Second))
	if err != nil || res == waitGone {
		return toolError("Something went wrong on the server. Try again.")
	}
	if res == waitTimeout {
		if m, err = s.closeWithDefault(ctx, m); err != nil {
			return toolError("Something went wrong on the server. Try again.")
		}
		out["timed_out"] = m.Ask.Status != "answered" && m.Ask.Status != "cancelled"
	} else if res == waitChanged {
		out["timed_out"] = m.Ask.Status == "expired"
	}
	out["status"], out["answer"] = m.Ask.Status, m.Ask.Answer
	return toolResult(out)
}

// ownAsk is a message of this channel that asks something.
func (s *Server) ownAsk(ctx context.Context, ch Channel, id int64) (Message, string) {
	m, ok, err := s.store.Message(ctx, id)
	if err != nil {
		return m, "Something went wrong on the server. Try again."
	}
	if !ok || m.ChannelID != ch.ID || m.Ask == nil {
		return m, fmt.Sprintf("This agent asked no question with id %d.", id)
	}
	return m, ""
}

func answerResult(m Message) map[string]any {
	a := askJSON(m.Ask)
	return toolResult(map[string]any{"id": m.ID, "status": a.Status, "answer": a.Answer, "answered_via": a.AnsweredVia,
		"answered_at": a.AnsweredAt})
}

func (s *Server) toolGetAnswer(ctx context.Context, ch Channel, args toolArgs) map[string]any {
	id := args.integer("id")
	m, msg := s.ownAsk(ctx, ch, id)
	if msg != "" {
		return toolError(msg)
	}
	wait := args.integer("wait_seconds")
	if wait > 0 && m.Ask.Status == "waiting" {
		if release, ok := s.hub.hold(ch.ID, s.cfg.HoldsPerChannel, s.cfg.HoldsTotal); ok {
			defer release()
			_, m2, err := s.waitAsk(ctx, nil, id, time.Now().Add(time.Duration(wait)*time.Second))
			if err == nil && m2.Ask != nil {
				m = m2
			}
		}
	}
	return answerResult(m)
}

func (s *Server) toolCancel(ctx context.Context, ch Channel, args toolArgs) map[string]any {
	id := args.integer("id")
	if _, msg := s.ownAsk(ctx, ch, id); msg != "" {
		return toolError(msg)
	}
	m, cancelled, err := s.cancel(ctx, id, ch.ID)
	if err != nil {
		return toolError("Something went wrong on the server. Try again.")
	}
	if cancelled {
		return toolResult(map[string]any{"id": id, "status": "cancelled"})
	}
	if m.Ask.Status == "answered" {
		return toolError("This question was already answered; get_answer reads the answer.")
	}
	return toolError("This question is already closed (" + m.Ask.Status + ").")
}
