// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package bridge

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dkorunic/artex-claude-code-bridge/internal/openai"
	"github.com/dkorunic/artex-claude-code-bridge/internal/textutil"
)

const (
	modelAlias  = "claude-code" // the model name ARTEX profiles use
	keyType     = "type"
	keyText     = "text"
	keyMessage  = "message"
	keyObject   = "object"
	keyModel    = "model"
	keyContent  = "content"
	keyRole     = "role"
	keyCreated  = "created"
	keyStatus   = "status"
	keyName     = "name"
	keyFunction = "function"
	keyResponse = "response"
	keyItem     = "item"
	keyDelta    = "delta"
	keyOutIdx   = "output_index"
	keyPartIdx  = "content_index"
)

// Handler returns the HTTP handler: client-address filter, browser guard and
// optional bearer auth in front of /v1/models, /v1/chat/completions and
// /v1/responses.
func (c *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	model := map[string]any{"id": modelAlias, keyObject: keyModel, keyCreated: 0, "owned_by": "anthropic"}
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{keyObject: "list", "data": []any{model}})
	})
	mux.HandleFunc("GET /v1/models/{model}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("model") != modelAlias {
			apiError(w, http.StatusNotFound, "model not found")

			return
		}
		writeJSON(w, http.StatusOK, model)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) { c.serve(w, r, chatFormat) })
	mux.HandleFunc("POST /v1/responses", func(w http.ResponseWriter, r *http.Request) { c.serve(w, r, responsesFormat) })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { apiError(w, http.StatusNotFound, "not found") })

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ap, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || !c.Guard.ClientAllowed(ap.Addr()) {
			rejectLog.printf("rejected client %q", r.RemoteAddr)
			apiError(w, 403, "client address not allowed")

			return
		}
		if msg, code := c.Guard.BrowserCheck(r); code != 0 {
			rejectLog.printf("rejected request from %q: %s", r.RemoteAddr, msg)
			apiError(w, code, msg)

			return
		}
		if c.APIKey != "" {
			// The scheme is case-insensitive (RFC 9110).
			auth := r.Header.Get("Authorization")
			scheme, got, ok := strings.Cut(auth, " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(got), []byte(c.APIKey)) != 1 {
				apiError(w, 401, "invalid API key")

				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// Request limits.
const (
	maxTools        = 512              // tools per request
	inflightPerSlot = 5                // in-flight requests allowed per -concurrency slot
	bodyReadTimeout = 60 * time.Second // to receive the request body
	writeTimeout    = 30 * time.Second // per response write (each SSE event too)
	maxBodyBytes    = 8 << 20          // request body
	maxModelLen     = 128              // request model name
	maxJSONValues   = 200_000          // JSON values in a request body
	maxArrayLen     = 10_000           // elements in any one JSON array
)

// keepaliveEvery is how often a streamed round sends an SSE comment while
// the CLI runs (a variable so tests can shorten it).
var keepaliveEvery = 15 * time.Second

// errRequestShape is a request body prescan rejected.
var errRequestShape = errors.New("request too complex")

// prescan bounds a request body's JSON shape before it is decoded: at most
// maxJSONValues values in total and maxArrayLen elements in any array. It
// streams tokens, so its own cost is small.
func prescan(body []byte) error {
	dec := jsontext.NewDecoder(bytes.NewReader(body), openai.Lenient)
	var arrays []int // element counts of the open arrays, innermost last
	inObject := []bool{}
	expectKey := false
	for values := 0; ; {
		tok, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			if len(inObject) > 0 || values == 0 { // truncated, or empty
				return fmt.Errorf("%w: invalid JSON: unexpected end of input", errRequestShape)
			}

			return nil
		}
		if err != nil {
			return fmt.Errorf("invalid JSON: %w", err)
		}
		if k := tok.Kind(); k == jsontext.KindEndObject || k == jsontext.KindEndArray {
			if k == jsontext.KindEndArray {
				arrays = arrays[:len(arrays)-1]
			}
			inObject = inObject[:len(inObject)-1]
			expectKey = len(inObject) > 0 && inObject[len(inObject)-1]

			continue
		}
		if expectKey { // an object key, not a value
			expectKey = false

			continue
		}
		if values++; values > maxJSONValues {
			return fmt.Errorf("%w: more than %d JSON values", errRequestShape, maxJSONValues)
		}
		if len(inObject) > 0 && !inObject[len(inObject)-1] {
			if arrays[len(arrays)-1]++; arrays[len(arrays)-1] > maxArrayLen {
				return fmt.Errorf("%w: an array has more than %d elements", errRequestShape, maxArrayLen)
			}
		}
		if k := tok.Kind(); k == jsontext.KindBeginObject || k == jsontext.KindBeginArray {
			inObject = append(inObject, k == jsontext.KindBeginObject)
			if k == jsontext.KindBeginArray {
				arrays = append(arrays, 0)
			}
		}
		expectKey = len(inObject) > 0 && inObject[len(inObject)-1]
	}
}

// rejectLog limits pre-auth rejection logging: any peer that can reach the
// listener could otherwise fill the disk with it.
var rejectLog = &limitedLog{max: 20, window: 10 * time.Second}

// limitedLog prints at most max lines per window, then one summary line.
type limitedLog struct {
	start      time.Time
	window     time.Duration
	n, dropped int
	max        int
	mu         sync.Mutex
}

func (l *limitedLog) printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now := time.Now(); now.Sub(l.start) > l.window {
		if l.dropped > 0 {
			log.Printf("(%d more rejections not logged)", l.dropped)
		}
		l.start, l.n, l.dropped = now, 0, 0
	}
	if l.n++; l.n > l.max {
		l.dropped++

		return
	}
	log.Printf(format, args...) //nolint:gosec // G706: every caller formats untrusted values with %q
}

// modelRe admits CLI aliases and full IDs, Bedrock (…-v1:0, ARNs) and Vertex
// (…@20250929) included. No leading "-": the name goes into argv.
var modelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/\-\[\]]*$`)

// checkRequest validates and normalises a decoded request, returning a 400
// message or "". tool_choice "none" drops the tools (plain mode); a named
// function keeps only that tool.
func checkRequest(req *openai.ChatRequest) string {
	if len(req.Messages) == 0 {
		return "messages is required"
	}
	if len(req.Model) > maxModelLen || (req.Model != "" && req.Model != modelAlias && !modelRe.MatchString(req.Model)) {
		return "invalid model name"
	}
	if req.N != nil && *req.N != 1 {
		return "only n=1 is supported"
	}
	for _, t := range req.Tools {
		if t.Type != "" && t.Type != keyFunction {
			return fmt.Sprintf("unsupported tool type %q (only \"function\")", textutil.Truncate(t.Type, 64))
		}
		if t.Function.Name == "" {
			return "every tool needs a function name"
		}
		// The schema is written to tools.json for the stubs: it must be a JSON
		// object, and valid UTF-8 (the request is decoded leniently, so invalid
		// bytes would only fail later, as an opaque 502).
		if p := bytes.TrimSpace(t.Function.Parameters); len(p) > 0 && string(p) != "null" &&
			(jsontext.Value(p).Kind() != jsontext.KindBeginObject || !jsontext.Value(p).IsValid()) {
			return fmt.Sprintf("tool %q: parameters must be a JSON Schema object", textutil.Truncate(t.Function.Name, 128))
		}
	}
	switch mode, name := req.ToolChoiceMode(); {
	case mode == "none":
		req.Tools = nil
	case name != "":
		i := slices.IndexFunc(req.Tools, func(t openai.Tool) bool { return t.Function.Name == name })
		if i < 0 {
			return fmt.Sprintf("tool_choice names %q, which is not in tools", textutil.Truncate(name, 128))
		}
		req.Tools = req.Tools[i : i+1]
	case mode == "required" && len(req.Tools) == 0:
		return `tool_choice "required" needs tools`
	}

	return ""
}

// apiFormat is one OpenAI API on the shared round path: parse turns a body
// into a chat request (an error is a 400), the rest render the outcome.
type apiFormat struct {
	parse       func(body []byte) (*openai.ChatRequest, error)
	reply       func(w http.ResponseWriter, req *openai.ChatRequest, res result)
	stream      func(s sse, req *openai.ChatRequest, res result)
	streamError func(s sse, req *openai.ChatRequest, code int, msg string)
}

var chatFormat = apiFormat{
	parse: func(body []byte) (*openai.ChatRequest, error) {
		var req openai.ChatRequest
		if err := json.Unmarshal(body, &req, openai.Lenient); err != nil {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}

		return &req, nil
	},
	reply:  chatReply,
	stream: chatStream,
	streamError: func(s sse, _ *openai.ChatRequest, code int, msg string) {
		s.send("", errorBody(code, msg))
		s.done()
	},
}

// sse writes Server-Sent Events, each under writeTimeout.
type sse struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

// send writes one event: an optional "event:" line, then v as JSON data.
func (s sse) send(event string, v any) {
	b, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		log.Printf("encode event: %v", err)

		return
	}
	_ = s.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if event != "" {
		fmt.Fprintf(s.w, "event: %s\n", event)
	}
	fmt.Fprintf(s.w, "data: %s\n\n", b)
}

// done ends a chat stream.
func (s sse) done() {
	_ = s.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	fmt.Fprint(s.w, "data: [DONE]\n\n")
}

// serve is the request path both APIs share: in-flight cap, body limits,
// validation, the round (streamed with keepalives or not) and error status.
func (c *Server) serve(w http.ResponseWriter, r *http.Request, f apiFormat) {
	// Bound everything in flight (reading, queued for a slot, running): each
	// waiter holds its decoded body, so an unbounded queue is a memory DoS.
	defer c.inflight.Add(-1)
	if c.inflight.Add(1) > int64(c.Concurrency*inflightPerSlot) {
		w.Header().Set("Retry-After", "10")
		apiError(w, http.StatusTooManyRequests, "too many requests in flight")

		return
	}
	// The body must arrive promptly (slowloris); rounds may still run long.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout))
	// Read the whole body (to EOF, so the server notices a client that goes
	// away) and check its shape before decoding: decoding `[{},{},…]` costs
	// ~150x the body in memory, so array sizes are bounded first.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		apiError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body over %d bytes", maxBodyBytes))

		return
	}
	if err != nil {
		apiError(w, 400, "reading body: "+err.Error())

		return
	}
	_ = rc.SetReadDeadline(time.Time{})
	if err := prescan(body); err != nil {
		apiError(w, 400, err.Error())

		return
	}
	req, err := f.parse(body)
	if err != nil {
		apiError(w, 400, err.Error())

		return
	}
	if len(req.Tools) > maxTools {
		apiError(w, 400, fmt.Sprintf("too many tools: %d (max %d)", len(req.Tools), maxTools))

		return
	}
	if msg := checkRequest(req); msg != "" {
		apiError(w, 400, msg)

		return
	}
	model := c.Model
	if req.Model != "" && req.Model != modelAlias {
		model = req.Model
	}
	if req.Model == "" {
		req.Model = modelAlias
	}

	ctx, cancel := context.WithTimeout(r.Context(), c.Timeout)
	defer cancel()

	if !req.Stream {
		res, err := c.complete(ctx, model, req)
		// A client that stops reading must not hold its in-flight slot forever.
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		if err != nil {
			c.writeError(w, err)

			return
		}
		f.reply(w, req, res)

		return
	}

	// Streaming: the CLI result arrives all at once, so keep the connection
	// alive with SSE comments and then emit the whole answer as events.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	// Canceled when the client stops reading (a keepalive write fails), so a
	// stalled reader can't hold its slot and CLI process until -timeout.
	ctx, cancelRound := context.WithCancel(ctx)
	defer cancelRound()
	type out struct {
		err error
		res result
	}
	done := make(chan out, 1)
	go func() {
		// This goroutine isn't covered by net/http's handler recovery: a panic
		// here would kill the whole bridge, so turn it into a failed round.
		defer func() {
			if p := recover(); p != nil {
				log.Printf("round panicked: %v", p)
				done <- out{err: errRoundPanic}
			}
		}()
		res, err := c.complete(ctx, model, req)
		done <- out{res: res, err: err}
	}()
	tick := time.NewTicker(keepaliveEvery)
	defer tick.Stop()
	committed := false // headers sent: from now on only SSE events can be written
	var o out
wait:
	for {
		select {
		case o = <-done:
			break wait
		case <-tick.C:
			_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
			_, err := fmt.Fprint(w, ": keepalive\n\n")
			committed = committed || err == nil // headers go out with the first write
			if ferr := rc.Flush(); err == nil && !errors.Is(ferr, http.ErrNotSupported) {
				err = ferr
			}
			if err != nil {
				cancelRound()
			}
		}
	}
	s := sse{w: w, rc: rc}
	if o.err != nil {
		if !committed { // still free to answer 429/503/… with Retry-After
			c.writeError(w, o.err)

			return
		}
		log.Printf("completion failed: %q", o.err.Error())
		f.streamError(s, req, errStatus(o.err), clientMessage(o.err, c.Timeout))

		return
	}
	f.stream(s, req, o.res)
}

// chatStream emits a finished round as chat.completion.chunk events.
func chatStream(s sse, req *openai.ChatRequest, res result) {
	id, created := "chatcmpl-"+textutil.RandHex(12), time.Now().Unix()
	chunk := func(choices []any, u *openai.Usage) {
		m := map[string]any{
			"id": id, keyObject: "chat.completion.chunk", keyCreated: created, keyModel: req.Model, "choices": choices,
		}
		if u != nil {
			m["usage"] = u
		}
		s.send("", m)
	}
	choice := func(delta map[string]any, finish any) []any {
		return []any{map[string]any{"index": 0, keyDelta: delta, "finish_reason": finish}}
	}
	chunk(choice(map[string]any{keyRole: openai.RoleAssistant, keyContent: res.content}, nil), nil)
	if len(res.calls) > 0 {
		calls := slices.Clone(res.calls)
		for i := range calls {
			calls[i].Index = &i
		}
		chunk(choice(map[string]any{"tool_calls": calls}, nil), nil)
	}
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		// As OpenAI does: a last chunk with no choices carries the usage.
		chunk(choice(map[string]any{}, finishReason(res)), nil)
		chunk([]any{}, &res.usage)
	} else { // usage on the finish chunk: not in the spec, but clients tolerate it
		chunk(choice(map[string]any{}, finishReason(res)), &res.usage)
	}
	s.done()
}

// chatReply answers a non-streaming request with a single chat.completion.
func chatReply(w http.ResponseWriter, req *openai.ChatRequest, res result) {
	msg := map[string]any{keyRole: openai.RoleAssistant, keyContent: nullIfEmpty(res.content)}
	if len(res.calls) > 0 {
		msg["tool_calls"] = res.calls
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": "chatcmpl-" + textutil.RandHex(12), keyObject: "chat.completion", keyCreated: time.Now().Unix(), keyModel: req.Model,
		"choices": []any{map[string]any{"index": 0, keyMessage: msg, "finish_reason": finishReason(res)}},
		"usage":   res.usage,
	})
}

func finishReason(r result) string {
	if len(r.calls) > 0 {
		return "tool_calls"
	}

	return "stop"
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}

	return s
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.MarshalWrite(w, v, json.Deterministic(true)); err != nil {
		log.Printf("write response: %v", err)
	}
}

func apiError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, errorBody(code, msg))
}

// errorBody is an OpenAI-style error object, typed by HTTP status so clients
// that branch on error.type (retry on rate limits, fail on bad requests) can.
func errorBody(code int, msg string) map[string]any {
	return map[string]any{"error": map[string]any{keyMessage: msg, keyType: errorType(code), "code": nil, "param": nil}}
}

// errorType is the OpenAI error type for an HTTP status.
func errorType(code int) string {
	typ := "invalid_request_error"
	switch {
	case code == http.StatusUnauthorized:
		typ = "authentication_error"
	case code == http.StatusForbidden:
		typ = "permission_error"
	case code == http.StatusNotFound:
		typ = "not_found_error"
	case code == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case code >= 500:
		typ = "server_error"
	}

	return typ
}

// errStatus is the HTTP status for a failed round: httpError's code, else 502.
func errStatus(err error) int {
	if he, ok := errors.AsType[*httpError](err); ok {
		return he.code
	}

	return http.StatusBadGateway
}

// writeError answers a failed round with its HTTP status (errStatus),
// Retry-After for 429/503, and a client-safe message.
func (c *Server) writeError(w http.ResponseWriter, err error) {
	log.Printf("completion failed: %q", err.Error())
	code := errStatus(err)
	if code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "60")
	}
	apiError(w, code, clientMessage(err, c.Timeout))
}
