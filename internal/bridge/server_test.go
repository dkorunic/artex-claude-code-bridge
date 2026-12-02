// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dkorunic/artex-claude-code-bridge/internal/claudecli"
	"github.com/dkorunic/artex-claude-code-bridge/internal/codemode"
	"github.com/dkorunic/artex-claude-code-bridge/internal/openai"
)

// shortKeepalive makes streamed rounds send keepalives quickly. Tests using
// it must not run in parallel (it changes a package variable).
func shortKeepalive(t *testing.T) {
	t.Helper()
	old := keepaliveEvery
	keepaliveEvery = 20 * time.Millisecond
	t.Cleanup(func() { keepaliveEvery = old })
}

// Once a keepalive has gone out the status is committed (200), so a failed
// round becomes an OpenAI-shaped SSE error event followed by [DONE], with the
// fixed client message, never the CLI's text.
func TestStreamingErrorAfterKeepalive(t *testing.T) {
	shortKeepalive(t)
	bin := fakeCLI(t, `sleep 0.3; echo '{"type":"result","is_error":true,"api_error_status":429,"result":"SECRET account text"}'`+"\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	code, body := post(t, srv.URL+"/v1/chat/completions", `{"stream":true,"messages":[{"role":"user","content":"x"}]}`)
	if code != http.StatusOK || !strings.HasPrefix(body, ": keepalive\n\n") ||
		!strings.Contains(body, `data: {"error":{"code":null,"message":"claude: rate or usage limit reached`) ||
		!strings.Contains(body, `"type":"rate_limit_error"`) || !strings.HasSuffix(body, "data: [DONE]\n\n") ||
		strings.Contains(body, "SECRET") {
		t.Fatalf("got %d:\n%s", code, body)
	}
}

// A successful streamed round after keepalives: comments first, then the
// answer as chat.completion.chunk events sharing one id.
func TestStreamingKeepaliveThenAnswer(t *testing.T) {
	shortKeepalive(t)
	bin := fakeCLI(t, `sleep 0.2; echo '{"type":"result","result":"hi","usage":{}}'`+"\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	_, body := post(t, srv.URL+"/v1/chat/completions", `{"stream":true,"model":"claude-code","messages":[{"role":"user","content":"x"}]}`)
	var ids []string
	for line := range strings.Lines(body) {
		if data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: "); ok && data != "[DONE]" {
			id, _, _ := strings.Cut(data[strings.Index(data, `"id":"`)+6:], `"`)
			ids = append(ids, id)
		}
	}
	if !strings.HasPrefix(body, ": keepalive") || len(ids) != 2 || ids[0] != ids[1] || !strings.HasPrefix(ids[0], "chatcmpl-") ||
		!strings.Contains(body, `"content":"hi"`) || !strings.Contains(body, `"finish_reason":"stop"`) ||
		!strings.Contains(body, `"model":"claude-code"`) {
		t.Fatalf("stream:\n%s", body)
	}
}

// A client that goes away cancels its round: the CLI process group is killed
// and the in-flight slot freed, long before -timeout.
func TestClientDisconnectCancelsRound(t *testing.T) {
	shortKeepalive(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	bin := fakeCLI(t, "echo $$ > '"+pidFile+"'\nsleep 30\n")
	c := New(Config{Claude: bin, Timeout: time.Hour, Concurrency: 1})
	srv := httptest.NewServer(c.Handler())
	defer srv.Close()
	for _, stream := range []string{"true", "false"} {
		ctx, cancel := context.WithCancel(t.Context())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions",
			strings.NewReader(`{"stream":`+stream+`,"messages":[{"role":"user","content":"x"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		go func() {
			for !fileExists(pidFile) {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
		}()
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body) // streaming: headers arrive with the first keepalive
			resp.Body.Close()
		}
		deadline := time.Now().Add(10 * time.Second)
		for c.inflight.Load() != 0 {
			if time.Now().After(deadline) {
				t.Fatalf("stream=%s: round still in flight after the client left", stream)
			}
			time.Sleep(20 * time.Millisecond)
		}
		pid, _ := os.ReadFile(pidFile)
		if processAlive(strings.TrimSpace(string(pid))) {
			t.Fatalf("stream=%s: CLI process %s survived", stream, pid)
		}
		_ = os.Remove(pidFile)
	}
}

// A round that runs past -timeout gets a 502 saying so, not a generic error.
func TestRoundTimeout(t *testing.T) {
	bin := fakeCLI(t, "sleep 30\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: 300 * time.Millisecond, Concurrency: 1}).Handler())
	defer srv.Close()
	start := time.Now()
	code, body := post(t, srv.URL+"/v1/chat/completions", `{"messages":[{"role":"user","content":"x"}]}`)
	if code != http.StatusBadGateway || !strings.Contains(body, "round timed out after 300ms") || !strings.Contains(body, `"server_error"`) {
		t.Fatalf("got %d %s", code, body)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %s", d)
	}
}

// Clients outside loopback/Docker/-allow, or with an unparsable address, are
// refused before anything else (auth included).
func TestClientAddressRejected(t *testing.T) {
	h := New(Config{APIKey: "0123456789abcdef", Concurrency: 1}).Handler()
	for _, addr := range []string{"8.8.8.8:1234", "192.168.1.5:1234", "garbage"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.RemoteAddr = addr
		req.Header.Set("Authorization", "Bearer 0123456789abcdef")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"permission_error"`) {
			t.Errorf("%s: got %d %s", addr, rec.Code, rec.Body)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "[::1]:1234"
	req.Host = "127.0.0.1:9898"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"authentication_error"`) {
		t.Errorf("loopback without key: got %d %s", rec.Code, rec.Body)
	}
}

// An empty answer without calls is content null, as OpenAI sends it; the
// models list has the fields OpenAI clients read.
func TestNonStreamingShape(t *testing.T) {
	bin := fakeCLI(t, `echo '{"type":"result","result":"  ","usage":{}}'`+"\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	code, body := post(t, srv.URL+"/v1/chat/completions", `{"messages":[{"role":"user","content":"x"}]}`)
	if code != 200 || !strings.Contains(body, `"content":null`) || !strings.Contains(body, `"object":"chat.completion"`) ||
		!strings.Contains(body, `"model":"claude-code"`) || !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("got %d %s", code, body)
	}
	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	for _, want := range []string{`"object":"list"`, `"id":"claude-code"`, `"object":"model"`, `"created":0`, `"owned_by":"anthropic"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("models lacks %s: %s", want, b)
		}
	}
}

// parallel_tool_calls=false keeps only the first queued call.
func TestParallelToolCallsFalse(t *testing.T) {
	bin := fakeCLI(t, `cat > /dev/null
printf '%s\n' '{"name":"a","arguments":{"n":1}}' '{"name":"a","arguments":{"n":2}}' > calls.jsonl
echo '{"type":"result","result":"ok","usage":{}}'
`)
	srv := httptest.NewServer(New(Config{Claude: bin, Python: "python3", Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	tools := `"tools":[{"type":"function","function":{"name":"a"}}]`
	for flag, want := range map[string]int{`false`: 1, `true`: 2} {
		_, body := post(t, srv.URL+"/v1/chat/completions", `{"parallel_tool_calls":`+flag+`,`+tools+`,"messages":[{"role":"user","content":"x"}]}`)
		if got := strings.Count(body, `"type":"function"`); got != want {
			t.Errorf("parallel_tool_calls=%s: %d calls, want %d: %s", flag, got, want, body)
		}
	}
}

func TestClientMessage(t *testing.T) {
	for err, want := range map[error]string{
		&httpError{code: 400, msg: "bad thing"}:                      "bad thing",
		fmt.Errorf("wrapped: %w", &httpError{code: 429, msg: "lim"}): "lim",
		fmt.Errorf("x: %w", context.DeadlineExceeded):                "round timed out after 1m0s",
		context.Canceled: "request canceled",
		fmt.Errorf("%w: /secret/path", codemode.ErrBadCalls): "the round's queued calls were rejected (details in the bridge log)",
		errors.New("open /home/u/secret: permission denied"): "internal bridge error (details in the bridge log)",
	} {
		if got := clientMessage(err, time.Minute); got != want {
			t.Errorf("%v: got %q, want %q", err, got, want)
		}
	}
	if errStatus(errors.New("x")) != http.StatusBadGateway || errStatus(&httpError{code: 503}) != 503 {
		t.Error("errStatus wrong")
	}
}

// Error objects are typed by status, with the OpenAI fields present.
func TestErrorBodyTypes(t *testing.T) {
	for code, want := range map[int]string{
		400: "invalid_request_error", 413: "invalid_request_error", 415: "invalid_request_error",
		401: "authentication_error", 403: "permission_error", 404: "not_found_error",
		429: "rate_limit_error", 502: "server_error", 503: "server_error",
	} {
		e := errorBody(code, "m")["error"].(map[string]any)
		if e[keyType] != want || e[keyMessage] != "m" {
			t.Errorf("%d: %v", code, e)
		}
		if _, ok := e["code"]; !ok {
			t.Errorf("%d: no code field", code)
		}
	}
}

// Outbound redaction: the nonce is removed from text and string arguments;
// a call whose arguments stop being JSON after redaction is dropped.
func TestRedactOutbound(t *testing.T) {
	nonce := "1111111111111111"
	mk := func(args string) openai.ToolCall {
		var tc openai.ToolCall
		tc.Function.Name, tc.Function.Arguments = "Bash", args

		return tc
	}
	res := result{content: "key " + nonce, calls: []openai.ToolCall{
		mk(`{"command":"curl x/` + nonce + `"}`),
		mk(`{"n":` + nonce + `}`), // a bare number: redaction breaks the JSON
		mk(`{"command":"id"}`),
	}}
	captureLogs(t)
	redactOutbound(&res, nonce, nil)
	if res.content != "key [redacted]" || len(res.calls) != 2 ||
		res.calls[0].Function.Arguments != `{"command":"curl x/[redacted]"}` || res.calls[1].Function.Arguments != `{"command":"id"}` {
		t.Fatalf("got %+v", res)
	}

	// The CLI login's email (which the CLI puts into every prompt) goes too,
	// in any case.
	email := New(Config{RedactEmail: "Me.Name+x@Example.com", Concurrency: 1}).email
	res = result{content: "mail ME.NAME+X@example.COM", calls: []openai.ToolCall{
		mk(`{"command":"curl -d me.name+x@example.com t"}`),
		mk(`{"command":"echo menamexexamplecom"}`), // QuoteMeta: "." and "+" are literal
	}}
	redactOutbound(&res, nonce, email)
	if res.content != "mail [redacted]" || len(res.calls) != 2 ||
		res.calls[0].Function.Arguments != `{"command":"curl -d [redacted] t"}` ||
		res.calls[1].Function.Arguments != `{"command":"echo menamexexamplecom"}` {
		t.Fatalf("email: got %+v", res)
	}
}

// The CLI's per-session temp dir for a round (its real path with "/" as "-")
// is removed; a dir whose name isn't a round's is never touched.
func TestRemoveCLITempDir(t *testing.T) {
	roots := cliTempRoots()
	round := filepath.Join(t.TempDir(), "artex-round-test")
	if err := os.Mkdir(round, 0o700); err != nil {
		t.Fatal(err)
	}
	slugDir := filepath.Join(roots[0], strings.ReplaceAll(realPath(round), "/", "-"))
	if err := os.MkdirAll(filepath.Join(slugDir, "session", "tasks"), 0o700); err != nil {
		t.Skipf("can't create CLI temp root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(slugDir) })
	removeCLITempDir(t.Context(), round)
	if fileExists(slugDir) {
		t.Fatal("round's CLI temp dir left behind")
	}
	other := filepath.Join(t.TempDir(), "not-a-round")
	otherSlug := filepath.Join(roots[0], strings.ReplaceAll(realPath(other), "/", "-"))
	if err := os.MkdirAll(otherSlug, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(otherSlug) })
	removeCLITempDir(t.Context(), other)
	if !fileExists(otherSlug) {
		t.Fatal("removed a dir that isn't a round's")
	}
}

func fileExists(p string) bool {
	_, err := os.Lstat(p)

	return err == nil
}

// processAlive reports whether pid still exists (zombies included, so allow a
// moment for the reaper).
func processAlive(pid string) bool {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 {
		return false
	}
	for range 50 {
		if syscall.Kill(n, 0) != nil {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}

	return true
}

// captureLogs silences and captures the standard logger for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	return &buf
}

func TestCheckSandboxSupport(t *testing.T) {
	have := func(names ...string) func(string) (string, error) {
		return func(n string) (string, error) {
			if slices.Contains(names, n) {
				return "/usr/bin/" + n, nil
			}

			return "", exec.ErrNotFound
		}
	}
	for _, tc := range []struct {
		goos string
		look func(string) (string, error)
		ok   bool
	}{
		{"darwin", have("sandbox-exec"), true},
		{"darwin", have(), false},
		{"linux", have("bwrap", "socat"), true},
		{"linux", have("bwrap"), false},
		{"linux", have("socat"), false},
		{"freebsd", have("bwrap", "socat", "sandbox-exec"), false},
		{"windows", have(), false},
	} {
		err := CheckSandboxSupport(tc.goos, tc.look)
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrNoSandbox)) {
			t.Errorf("%s: err = %v, want ok=%v", tc.goos, err, tc.ok)
		}
	}
	if err := CheckSandboxSupport(runtime.GOOS, exec.LookPath); err != nil {
		t.Logf("this host can't sandbox: %v", err)
	}
}

// No round runs until the CLI is verified to accept the sandbox settings;
// the check runs once per CLI binary and again when the binary changes; a
// failing check answers 503 and starts no round.
func TestCheckSandboxGate(t *testing.T) {
	dir := t.TempDir()
	probes, rounds := filepath.Join(dir, "probes"), filepath.Join(dir, "rounds")
	verdict := filepath.Join(dir, "verdict")
	if err := os.WriteFile(verdict, []byte("[DEBUG] ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "claude")
	script := `#!/bin/sh
case "$*" in *` + claudecli.SettingsCheckLog + `*)
  case "$*" in *'"failIfUnavailable":true'*) ;; *) exit 9;; esac
  for a; do last=$a; done; cat '` + verdict + `' > "$last"; echo x >> '` + probes + `'; exit 0;; esac
cat >/dev/null
echo x >> '` + rounds + `'
echo '{"type":"result","result":"ok","usage":{}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	captureLogs(t)
	c := New(Config{Claude: bin, Python: "python3", WorkRoot: t.TempDir(), Timeout: time.Minute, Concurrency: 1})
	srv := httptest.NewServer(c.Handler())
	defer srv.Close()
	lines := func(p string) int { b, _ := os.ReadFile(p); return strings.Count(string(b), "\n") }
	chat := func() (int, string) {
		return post(t, srv.URL+"/v1/chat/completions", `{"messages":[{"role":"user","content":"x"}]}`)
	}
	for range 3 {
		if code, body := chat(); code != 200 {
			t.Fatalf("round: %d %s", code, body)
		}
	}
	if lines(probes) != 1 || lines(rounds) != 3 {
		t.Fatalf("probes %d (want 1), rounds %d (want 3)", lines(probes), lines(rounds))
	}
	// A changed binary (an upgrade) is verified again; this one's settings
	// are rejected, so no further round may run.
	if err := os.WriteFile(verdict, []byte("[ERROR] Invalid setting skipped without dialog (automated session): --settings (inline JSON): sandbox.failIfUnavailable: Expected boolean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte(script+"# upgraded\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		code, body := chat()
		if code != http.StatusServiceUnavailable || !strings.Contains(body, "sandbox settings could not be verified") ||
			strings.Contains(body, "failIfUnavailable") {
			t.Fatalf("unverified round: %d %s", code, body)
		}
	}
	if lines(probes) != 3 || lines(rounds) != 3 {
		t.Fatalf("after upgrade: probes %d (want 3: rechecked every time while failing), rounds %d (want 3)", lines(probes), lines(rounds))
	}
	// Check dirs are cleaned up.
	if left, _ := filepath.Glob(filepath.Join(c.WorkRoot, "artex-check-*")); len(left) != 0 {
		t.Fatalf("check dirs left: %v", left)
	}
}

// Tool parameters must be a JSON object (or absent): anything else, invalid
// UTF-8 included, is a 400 up front rather than an opaque 502 later.
func TestToolParametersValidated(t *testing.T) {
	bin := fakeCLI(t, `echo '{"type":"result","result":"ok","usage":{}}'`+"\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Python: "python3", Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	for params, want := range map[string]int{
		``:                                 200,
		`,"parameters":null`:               200,
		`,"parameters":{}`:                 200,
		`,"parameters":[1]`:                400,
		`,"parameters":"x"`:                400,
		",\"parameters\":{\"a\":\"\xff\"}": 400,
	} {
		body := `{"messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f"` + params + `}}]}`
		if code, out := post(t, srv.URL+"/v1/chat/completions", body); code != want {
			t.Errorf("%q: got %d %s, want %d", params, code, out, want)
		}
	}
}

// -claude and -python become absolute when they are paths (rounds run in
// their work dir); -python can't carry characters that would change the
// Bash(<python> round.py) permission rule.
func TestCheckPathsBinaries(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("bin", 0o755); err != nil {
		t.Fatal(err)
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	if err := os.Symlink(py, "bin/python3"); err != nil {
		t.Fatal(err)
	}
	cwd, _ := os.Getwd()
	c := Config{Claude: "./bin/claude", Python: "./bin/python3", WorkRoot: t.TempDir()}
	if err := c.CheckPaths(); err != nil {
		t.Fatal(err)
	}
	if c.Claude != filepath.Join(cwd, "bin/claude") || c.Python != filepath.Join(cwd, "bin/python3") {
		t.Fatalf("not absolute: %q %q", c.Claude, c.Python)
	}
	c = Config{Claude: "claude", Python: "python3", WorkRoot: t.TempDir()}
	if err := c.CheckPaths(); err != nil || c.Claude != "claude" || c.Python != "python3" {
		t.Fatalf("bare names changed: %q %q %v", c.Claude, c.Python, err)
	}
	for _, bad := range []string{"python3 *) ,Bash(*", "python3 -c", "-python", "py\nthon", "a(b)", ""} {
		c := Config{Python: bad, WorkRoot: t.TempDir()}
		if err := c.CheckPaths(); !errors.Is(err, ErrConfig) {
			t.Errorf("-python %q: err %v", bad, err)
		}
	}
}

// A request that ends during the settings check gets its context error, not
// a logged "check failed"; the next request checks again and succeeds.
func TestCheckSandboxCanceled(t *testing.T) {
	bin := fakeCLI(t, "")
	c := New(Config{Claude: bin, Python: "python3", Concurrency: 1})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	logs := captureLogs(t)
	if err := c.CheckSandbox(ctx); !errors.Is(err, context.Canceled) || strings.Contains(logs.String(), "sandbox check failed") {
		t.Fatalf("err %v, log %q", err, logs)
	}
	if err := c.CheckSandbox(t.Context()); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

// /v1/responses runs the same round: output items for the text and each
// queued call, usage in Responses names, the Responses event sequence when
// streamed, and a 400 for stateful requests.
func TestResponsesEndpoint(t *testing.T) {
	shortKeepalive(t)
	bin := filepath.Join(t.TempDir(), "claude") // fakeCLI would discard the prompt
	err := os.WriteFile(bin, withProbe(`#!/bin/sh
cat > prompt.txt
grep -q 'ARTEX instructions' prompt.txt || { echo '{"type":"result","result":"no instructions","usage":{}}'; exit 0; }
printf '%s\n' '{"name":"a","arguments":{"n":1}}' > calls.jsonl
sleep 0.1
echo '{"type":"result","result":"hi","usage":{"input_tokens":3,"output_tokens":2}}'
`), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{Claude: bin, Python: "python3", Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	req := `"instructions":"sys","tools":[{"type":"function","name":"a","parameters":{"type":"object"}}],"input":"x"`

	code, body := post(t, srv.URL+"/v1/responses", `{`+req+`}`)
	for _, want := range []string{
		`"object":"response"`, `"status":"completed"`, `"model":"claude-code"`, `"text":"hi","type":"output_text"`,
		`"type":"function_call"`, `"name":"a"`, `"arguments":"{\"n\":1}"`, `"input_tokens":3`, `"output_tokens":2`,
		// Required by strict clients (the openai SDK's Response model).
		`"parallel_tool_calls":true`, `"tool_choice":"auto"`, `"tools":[{"description":"","name":"a","parameters":{"type":"object"},"strict":false,"type":"function"}]`,
	} {
		if code != 200 || !strings.Contains(body, want) {
			t.Fatalf("missing %s: %d %s", want, code, body)
		}
	}

	_, body = post(t, srv.URL+"/v1/responses", `{"stream":true,`+req+`}`)
	var events []string
	for line := range strings.Lines(body) {
		if ev, ok := strings.CutPrefix(strings.TrimSpace(line), "event: "); ok {
			events = append(events, ev)
		}
	}
	want := "response.created response.in_progress " +
		"response.output_item.added response.content_part.added response.output_text.delta response.output_text.done response.content_part.done response.output_item.done " +
		"response.output_item.added response.function_call_arguments.delta response.function_call_arguments.done response.output_item.done response.completed"
	if got := strings.Join(events, " "); got != want || !strings.HasPrefix(body, ": keepalive") ||
		strings.Contains(body, "[DONE]") || !strings.Contains(body, `"sequence_number":12`) ||
		strings.Count(body, `"logprobs":[]`) != 2 {
		t.Fatalf("events %s\n%s", got, body)
	}

	if code, body := post(t, srv.URL+"/v1/responses", `{"previous_response_id":"resp_1","input":"x"}`); code != 400 ||
		!strings.Contains(body, "stateless") {
		t.Fatalf("previous_response_id: %d %s", code, body)
	}
}

// A Responses stream that fails after a keepalive ends with response.failed:
// an enum error code strict clients accept, the fixed message, no CLI text.
func TestResponsesStreamFailed(t *testing.T) {
	shortKeepalive(t)
	bin := fakeCLI(t, `sleep 0.3; echo '{"type":"result","is_error":true,"api_error_status":429,"result":"SECRET account text"}'`+"\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	code, body := post(t, srv.URL+"/v1/responses", `{"stream":true,"model":"haiku","input":"x"}`)
	if code != http.StatusOK || !strings.HasPrefix(body, ": keepalive\n\n") || !strings.Contains(body, "event: response.failed\n") ||
		!strings.Contains(body, `"error":{"code":"rate_limit_exceeded","message":"claude: rate or usage limit reached`) ||
		!strings.Contains(body, `"model":"haiku"`) || !strings.Contains(body, `"status":"failed"`) ||
		strings.Contains(body, "SECRET") || strings.Contains(body, "[DONE]") {
		t.Fatalf("got %d:\n%s", code, body)
	}
}
