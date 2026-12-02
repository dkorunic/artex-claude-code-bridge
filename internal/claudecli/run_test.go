// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package claudecli

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeCLI writes an executable shell script standing in for `claude`.
func fakeCLI(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}

	return bin
}

// captureLog redirects the standard logger for the test's duration.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	return &buf
}

// Run sends one stream-json user message on stdin (one text block per prompt
// block), runs in dir with exactly the given env, and parses the result and
// rate-limit lines from stdout. A quoted "type":"result" inside an assistant
// message (escaped in JSON) must not be taken for the result line.
func TestRunParsesOutput(t *testing.T) {
	dir := t.TempDir()
	bin := fakeCLI(t, `cat > stdin.json
env > env.txt
echo '{"type":"system","subtype":"init"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"{\"type\":\"result\"} in text"}]}}'
echo '{"type":"rate_limit_event","rate_limit_info":{"resetsAt":1700000000,"isUsingOverage":true,"unifiedWindows":{"5h":{"utilization":0.5}}}}'
printf '{"type":"result","result":"done \377","is_error":false,"duration_api_ms":1234,"usage":{"input_tokens":1,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":4}}\n'
`)
	out, rl, started, err := Run(t.Context(), bin, time.Minute, []string{"-p"}, []string{"PATH=/usr/bin:/bin", "CANARY=1"}, dir, []string{"header", "msg1"})
	if err != nil {
		t.Fatal(err)
	}
	if started.IsZero() || out.Type != "result" || out.Result != "done �" || out.APIMs != 1234 ||
		out.Usage.Input != 1 || out.Usage.CacheCreation != 2 || out.Usage.CacheRead != 3 || out.Usage.Output != 4 {
		t.Fatalf("result %+v", out)
	}
	if !rl.Info.IsUsingOverage || rl.Info.ResetsAt != 1700000000 || rl.Info.Windows["5h"].Utilization != 0.5 {
		t.Fatalf("rate limit %+v", rl)
	}
	stdin, err := os.ReadFile(filepath.Join(dir, "stdin.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(stdin, []byte("\n")) != 1 {
		t.Fatalf("stdin must be one stream-json line: %q", stdin)
	}
	var msg struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdin), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "user" || msg.Message.Role != "user" || len(msg.Message.Content) != 2 ||
		msg.Message.Content[0].Text != "header" || msg.Message.Content[1].Text != "msg1" || msg.Message.Content[1].Type != "text" {
		t.Fatalf("stdin message %+v", msg)
	}
	env, err := os.ReadFile(filepath.Join(dir, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "CANARY=1") || strings.Contains(string(env), "HOME=") {
		t.Fatalf("child env is not exactly the given env:\n%s", env)
	}
}

// A CLI that fails keeps its output in the bridge log only; the error is
// generic and the rate-limit event is still returned.
func TestRunFailure(t *testing.T) {
	logs := captureLog(t)
	bin := fakeCLI(t, `cat >/dev/null
echo '{"type":"rate_limit_event","rate_limit_info":{"isUsingOverage":true}}'
echo 'SECRET-STDERR' >&2
exit 3
`)
	_, rl, _, err := Run(t.Context(), bin, time.Minute, nil, nil, t.TempDir(), []string{"x"})
	if !errors.Is(err, errClaude) || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("err = %v", err)
	}
	if !rl.Info.IsUsingOverage {
		t.Fatal("rate-limit event lost on failure")
	}
	if !strings.Contains(logs.String(), "SECRET-STDERR") {
		t.Fatalf("stderr not logged: %s", logs)
	}
}

// Exit 0 without a result line is an error, not an empty answer.
func TestRunNoResult(t *testing.T) {
	captureLog(t)
	bin := fakeCLI(t, "cat >/dev/null\necho 'not json'\n")
	if _, _, _, err := Run(t.Context(), bin, time.Minute, nil, nil, t.TempDir(), nil); !errors.Is(err, errNoResult) {
		t.Fatalf("err = %v", err)
	}
}

// A round whose context ends is killed promptly and reports the context error.
func TestRunContextDeadline(t *testing.T) {
	captureLog(t)
	bin := fakeCLI(t, "cat >/dev/null\nsleep 30\n")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, _, err := Run(ctx, bin, time.Minute, nil, nil, t.TempDir(), nil)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errClaude) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("killed after %s", d)
	}
}

// groupCommand applies the CPU limit (whole seconds, at least 1), runs in its
// own process group, and passes arguments positionally, never interpreted.
func TestGroupCommand(t *testing.T) {
	for cpu, want := range map[time.Duration]string{7 * time.Second: "7", 0: "1", 1500 * time.Millisecond: "1"} {
		out, err := groupCommand(t.Context(), "/bin/sh", cpu, "-c", "ulimit -t").Output()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("cpu %s: ulimit -t = %q (err %v), want %s", cpu, out, err, want)
		}
	}
	cmd := groupCommand(t.Context(), "/bin/sh", time.Minute, "-c", `printf '%s|' "$@"; ps -o pgid= -p $$`, "sh", "$(id)", "a b")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	args, pgid, _ := strings.Cut(string(out), "|a b|")
	if args != "$(id)" || strings.TrimSpace(pgid) != strconv.Itoa(cmd.Process.Pid) {
		t.Fatalf("output %q (pid %d)", out, cmd.Process.Pid)
	}
	if killGroup(cmd.Process.Pid) != nil {
		t.Fatal("killGroup of a finished group must be nil (ESRCH)")
	}
}

// CheckLogin logs the login state, auth method and plan, never the account's
// email or organisation, and warns on a logged-out or broken CLI.
func TestCheckLogin(t *testing.T) {
	for _, tc := range []struct {
		script, want string
	}{
		{`echo '{"loggedIn":true,"authMethod":"claude.ai","subscriptionType":"max","email":"me@example.com","orgName":"Acme"}'`, "Claude Code login: claude.ai (max)"},
		{`echo '{"loggedIn":false}'`, "not logged in"},
		{`echo garbage; exit 1`, "could not check Claude Code login"},
	} {
		logs := captureLog(t)
		email := CheckLogin(fakeCLI(t, tc.script+"\n"), nil)
		if got := logs.String(); !strings.Contains(got, tc.want) || strings.Contains(got, "example.com") || strings.Contains(got, "Acme") {
			t.Errorf("%s: log %q", tc.script, got)
		}
		// The email is returned for redaction (and the exposure warned about), never logged.
		if strings.Contains(tc.script, "me@example.com") != (email == "me@example.com") ||
			(email != "") != strings.Contains(logs.String(), "email address into every prompt") {
			t.Errorf("%s: email %q, log %q", tc.script, email, logs.String())
		}
	}
	// It runs `auth status --json` with the allowlisted environment only.
	captureLog(t)
	dir := t.TempDir()
	t.Setenv("GITHUB_TOKEN", "leak")
	CheckLogin(fakeCLI(t, `echo "$@" > '`+dir+`/args'; env > '`+dir+`/env'; echo '{}'`+"\n"), nil)
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	env, _ := os.ReadFile(filepath.Join(dir, "env"))
	if strings.TrimSpace(string(args)) != "auth status --json" || strings.Contains(string(env), "GITHUB_TOKEN") {
		t.Fatalf("args %q, env:\n%s", args, env)
	}
}

// Every round, plain or code mode, carries the fail-closed sandbox settings.
func TestSandboxAlwaysOn(t *testing.T) {
	for _, codeMode := range []bool{true, false} {
		args, err := Options{Python: "python3"}.Args("opus", codeMode)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.Index(args, "--settings")
		if i < 0 {
			t.Fatalf("codeMode=%v: no --settings", codeMode)
		}
		var s struct {
			Sandbox struct {
				Enabled, FailIfUnavailable, AllowUnsandboxedCommands, AutoAllowBashIfSandboxed *bool
				Network                                                                        struct {
					AllowedDomains *[]string `json:"allowedDomains"`
				} `json:"network"`
			} `json:"sandbox"`
		}
		if err := json.Unmarshal([]byte(args[i+1]), &s, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Fatal(err)
		}
		sb := s.Sandbox
		if sb.Enabled == nil || !*sb.Enabled || sb.FailIfUnavailable == nil || !*sb.FailIfUnavailable ||
			sb.AllowUnsandboxedCommands == nil || *sb.AllowUnsandboxedCommands ||
			sb.AutoAllowBashIfSandboxed == nil || *sb.AutoAllowBashIfSandboxed ||
			sb.Network.AllowedDomains == nil || len(*sb.Network.AllowedDomains) != 0 {
			t.Fatalf("codeMode=%v: sandbox settings %s", codeMode, args[i+1])
		}
	}
}

// CheckSettings passes the args through unchanged plus --debug-file, gives
// the CLI an empty stdin, and fails closed on a skipped setting, a missing
// debug log or a failing CLI.
func TestCheckSettings(t *testing.T) {
	captureLog(t)
	for _, tc := range []struct {
		name, script string
		wantErr      error
	}{
		{"accepted", `echo '[DEBUG] fine' > "$last"`, nil},
		{"skipped setting", `echo '[ERROR] Invalid setting skipped without dialog (automated session): --settings (inline JSON): sandbox.x: bad' > "$last"`, ErrSettingsRejected},
		{"other settings file", `echo '[ERROR] Invalid setting skipped: managed-settings.json: x' > "$last"`, nil},
		{"no debug log", `:`, ErrSettingsRejected},
		{"empty debug log", `: > "$last"`, ErrSettingsRejected},
		{"CLI fails", `exit 2`, errClaude},
	} {
		dir := t.TempDir()
		bin := fakeCLI(t, `[ -t 0 ] || [ -z "$(cat)" ] || { echo 'stdin not empty' > "$PWD/err"; }
echo "$@" > "$PWD/args"
for a; do last=$a; done
`+tc.script+"\n")
		err := CheckSettings(t.Context(), bin, []string{"-p", "--settings", "{}"}, []string{"PATH=/usr/bin:/bin"}, dir)
		if (tc.wantErr == nil) != (err == nil) || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.wantErr)
		}
		if _, e := os.Stat(filepath.Join(dir, "err")); e == nil {
			t.Errorf("%s: CLI got a non-empty stdin", tc.name)
		}
		args, _ := os.ReadFile(filepath.Join(dir, "args"))
		if want := "-p --settings {} --debug-file " + filepath.Join(dir, SettingsCheckLog); strings.TrimSpace(string(args)) != want {
			t.Errorf("%s: args %q, want %q", tc.name, args, want)
		}
	}
}

// Only lines whose top-level type is "result" count, each decoded fresh:
// json/v2 merges into an existing struct, so an earlier matching line's
// is_error once leaked into a successful result.
// A round ended by StopHook has an empty result: the reply is the latest
// assistant text, written before the tool calls. A real result wins.
func TestRunHookStoppedUsesAssistantText(t *testing.T) {
	bin := fakeCLI(t, `cat >/dev/null
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"first try"}]}}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"queued a scan"},{"type":"tool_use","name":"Write"}]}}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash"}]}}'
echo '{"type":"result","result":"","terminal_reason":"hook_stopped"}'
`)
	out, _, _, err := Run(t.Context(), bin, time.Minute, nil, nil, t.TempDir(), nil)
	if err != nil || out.Result != "queued a scan" {
		t.Fatalf("result %q err %v", out.Result, err)
	}
}

func TestRunResultNotMerged(t *testing.T) {
	bin := fakeCLI(t, `cat >/dev/null
echo '{"type":"system","note":{"type":"result"},"is_error":true,"api_error_status":429,"result":"stale"}'
echo '{"type":"rate_limit_event","rate_limit_info":{"isUsingOverage":true}}'
echo '{"type":"assistant","x":{"type":"rate_limit_event"},"rate_limit_info":{"resetsAt":1}}'
echo '{"type":"result","result":"ok"}'
`)
	out, rl, _, err := Run(t.Context(), bin, time.Minute, nil, nil, t.TempDir(), nil)
	if err != nil || out.IsError || out.APIStatus != 0 || out.Result != "ok" {
		t.Fatalf("result %+v err %v", out, err)
	}
	if !rl.Info.IsUsingOverage || rl.Info.ResetsAt != 0 {
		t.Fatalf("rate limit %+v", rl)
	}
}
