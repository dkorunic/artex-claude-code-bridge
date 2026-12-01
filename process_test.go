// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary act as the bridge itself (BRIDGE_TEST_MAIN=1),
// so startup checks and signal handling run end to end in a real process.
func TestMain(m *testing.M) {
	if os.Getenv("BRIDGE_TEST_MAIN") == "1" {
		os.Args = append([]string{"artex-claude-code-bridge"}, strings.Fields(os.Getenv("BRIDGE_TEST_ARGS"))...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const testKey = "0123456789abcdef0123"

// syncLog collects the bridge's stderr; the test reads it concurrently.
type syncLog struct {
	b  strings.Builder
	mu sync.Mutex
}

func (l *syncLog) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.WriteString(line)
	l.b.WriteByte('\n')
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.String()
}

// bridgeProc is a bridge started from the test binary.
type bridgeProc struct {
	cmd    *exec.Cmd
	logs   *syncLog
	done   chan error
	addr   string
	runDir string
}

// startBridge runs the bridge with args and a minimal environment, waiting
// until it listens. The fake CLI answers `auth status` and, for a round,
// records its pid and sleeps as long as the "sleep" file in dir says.
func startBridge(t *testing.T, dir string, args ...string) *bridgeProc {
	t.Helper()
	bin := filepath.Join(dir, "claude")
	script := `#!/bin/sh
case "$*" in *settings-check.log*) for a; do last=$a; done; echo ok > "$last"; exit 0;; esac
case "$1" in auth) echo '{"loggedIn":true,"authMethod":"test","subscriptionType":"none"}'; exit 0;; esac
cat >/dev/null
echo $$ > '` + dir + `/pid'
sleep "$(cat '` + dir + `/sleep')"
echo '{"type":"result","result":"done","usage":{}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	base := []string{"-listen", "127.0.0.1:0", "-docker=false", "-claude", bin, "-workdir", work, "-timeout", "20s"}
	cmd := exec.Command(os.Args[0])
	cmd.Env = []string{
		"BRIDGE_TEST_MAIN=1", "BRIDGE_TEST_ARGS=" + strings.Join(append(base, args...), " "),
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "BRIDGE_API_KEY=" + testKey,
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &bridgeProc{cmd: cmd, logs: &syncLog{}, done: make(chan error, 1)}
	listening := make(chan string, 1)
	lines := make(chan string, 100)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			lines <- sc.Text()
		}
		if err := sc.Err(); err != nil {
			lines <- "reading stderr: " + err.Error()
		}
		close(lines)
	}()
	go func() {
		re := regexp.MustCompile(`listening on (\S+)`)
		for l := range lines {
			p.logs.add(l)
			if m := re.FindStringSubmatch(l); m != nil {
				listening <- m[1]
			}
		}
		p.done <- cmd.Wait()
	}()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	select {
	case p.addr = <-listening:
	case err := <-p.done:
		t.Fatalf("bridge exited early (%v):\n%s", err, p.logs)
	case <-time.After(20 * time.Second):
		t.Fatalf("bridge didn't start:\n%s", p.logs)
	}
	iso := filepath.Join(work, fmt.Sprintf("artex-bridge-%d", os.Getuid()))
	entries, _ := os.ReadDir(iso)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), fmt.Sprintf("run-%d-", cmd.Process.Pid)) {
			p.runDir = filepath.Join(iso, e.Name())
		}
	}
	if p.runDir == "" {
		t.Fatalf("no run root in %s", iso)
	}

	return p
}

// chat sends one round; safe to call from any goroutine (no t.Fatal).
func (p *bridgeProc) chat() (int, string) {
	req, err := http.NewRequest(http.MethodPost, "http://"+p.addr+"/v1/chat/completions",
		strings.NewReader(`{"messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)

	return resp.StatusCode, string(b)
}

func (p *bridgeProc) wait(t *testing.T, limit time.Duration) {
	t.Helper()
	select {
	case err := <-p.done:
		if err != nil {
			t.Fatalf("bridge exited with %v:\n%s", err, p.logs)
		}
	case <-time.After(limit):
		t.Fatalf("bridge didn't exit within %s:\n%s", limit, p.logs)
	}
}

func waitFile(t *testing.T, path string) string {
	t.Helper()
	for range 500 {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			return strings.TrimSpace(string(b))
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", path)

	return ""
}

// skipIfPythonUnderHome: CheckPaths refuses a python3 under $HOME.
func skipIfPythonUnderHome(t *testing.T) {
	t.Helper()
	py, err := exec.LookPath("python3")
	home, _ := os.UserHomeDir()
	if err != nil || (home != "" && strings.HasPrefix(py, home+"/")) {
		t.Skip("needs a python3 outside $HOME")
	}
}

// The first SIGTERM drains: an in-flight round still completes, then the
// bridge exits 0 and removes its run root.
func TestGracefulShutdownDrains(t *testing.T) {
	skipIfPythonUnderHome(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sleep"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := startBridge(t, dir)
	if !strings.Contains(p.logs.String(), "Claude Code login: test (none)") {
		t.Errorf("login check not logged:\n%s", p.logs)
	}
	type reply struct {
		body string
		code int
	}
	got := make(chan reply, 1)
	go func() { c, b := p.chat(); got <- reply{code: c, body: b} }()
	waitFile(t, filepath.Join(dir, "pid"))
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.code != http.StatusOK || !strings.Contains(r.body, `"content":"done"`) {
		t.Fatalf("in-flight round during drain: %d %s", r.code, r.body)
	}
	p.wait(t, 15*time.Second)
	if _, err := os.Stat(p.runDir); !os.IsNotExist(err) {
		t.Fatalf("run root %s left behind (%v)", p.runDir, err)
	}
}

// A second signal stops waiting: in-flight rounds' CLI processes are killed
// and the bridge exits promptly instead of after the round's 30 s.
func TestSecondSignalKillsRounds(t *testing.T) {
	skipIfPythonUnderHome(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sleep"), []byte("30"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := startBridge(t, dir)
	go p.chat()
	pid, err := strconv.Atoi(waitFile(t, filepath.Join(dir, "pid")))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	time.Sleep(300 * time.Millisecond)
	_ = p.cmd.Process.Signal(syscall.SIGINT)
	p.wait(t, 20*time.Second)
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("exit took %s", d)
	}
	for range 50 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("round CLI %d survived the forced shutdown", pid)
}

// Startup refuses unsafe or broken configurations with a non-zero exit.
func TestStartupRefusals(t *testing.T) {
	for _, tc := range []struct {
		env  []string
		args string
		want string
	}{
		{nil, "", "BRIDGE_API_KEY must be set"},
		{[]string{"BRIDGE_API_KEY=short"}, "", "at least 16 characters"},
		{[]string{"BRIDGE_API_KEY=" + testKey, "ANTHROPIC_API_KEY=sk-x"}, "", "ANTHROPIC_API_KEY is set"},
		{[]string{"BRIDGE_API_KEY=" + testKey}, "-claude /bin/false -concurrency 0", "-concurrency must be at least 1"},
		{[]string{"BRIDGE_API_KEY=" + testKey}, "-claude /bin/false -allow 8.8.8.0/24", "must be a private CIDR"},
		// The sandbox can't be switched off, and a CLI that can't be verified
		// to accept the sandbox settings stops the bridge before it listens.
		{[]string{"BRIDGE_API_KEY=" + testKey}, "-sandbox=false", "flag provided but not defined: -sandbox"},
		{[]string{"BRIDGE_API_KEY=" + testKey}, "-claude /bin/false -docker=false", "refusing to start"},
	} {
		cmd := exec.Command(os.Args[0])
		args := "-workdir " + t.TempDir() + " " + tc.args // never leave run roots in the real temp dir
		cmd.Env = append([]string{"BRIDGE_TEST_MAIN=1", "BRIDGE_TEST_ARGS=" + args, "PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, tc.env...)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), tc.want) {
			t.Errorf("%v %q: err %v, output:\n%s", tc.env, tc.args, err, out)
		}
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = []string{"BRIDGE_TEST_MAIN=1", "BRIDGE_TEST_ARGS=-version"}
	if out, err := cmd.Output(); err != nil || !strings.HasPrefix(string(out), "artex-claude-code-bridge ") {
		t.Errorf("-version: %v %q", err, out)
	}
}
