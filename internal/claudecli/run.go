// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package claudecli

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/dkorunic/artex-claude-code-bridge/internal/textutil"
)

// lenient accepts invalid UTF-8 and lone surrogates in the CLI's output (the
// model's text can contain them; JSON.stringify escapes lone surrogates),
// as encoding/json v1 did, instead of losing the whole result line.
var lenient = jsontext.AllowInvalidUTF8(true)

var (
	errClaude   = errors.New("claude")
	errNoResult = errors.New("claude: no result in output")
)

// Result is the CLI's final stream-json "result" line.
type Result struct {
	Type      string `json:"type"`
	Result    string `json:"result"`
	IsError   bool   `json:"is_error"`
	APIStatus int    `json:"api_error_status"`
	APIMs     int64  `json:"duration_api_ms"`
	Usage     struct {
		Input         int `json:"input_tokens"`
		CacheCreation int `json:"cache_creation_input_tokens"`
		CacheRead     int `json:"cache_read_input_tokens"`
		Output        int `json:"output_tokens"`
	} `json:"usage"`
}

// RateLimit is the CLI's last stream-json "rate_limit_event" line.
type RateLimit struct {
	Info struct {
		ResetsAt       int64 `json:"resetsAt"`
		IsUsingOverage bool  `json:"isUsingOverage"`
		Windows        map[string]struct {
			Utilization float64 `json:"utilization"`
		} `json:"unifiedWindows"`
	} `json:"rate_limit_info"`
}

// Run runs one CLI round in dir and parses its stream-json output. The prompt
// goes via stdin (planner prompts can be far larger than argv limits) as one
// content block per message, so each round's prompt extends the previous one
// and Anthropic's prompt cache can reuse it. The rate-limit event is returned
// even when err is set, so callers can still act on it. started is when the
// process was launched.
// cpu caps the CPU time of every process in the round's tree (see groupCommand).
func Run(ctx context.Context, binary string, cpu time.Duration, args, env []string, dir string, blocks []string) (Result, RateLimit, time.Time, error) {
	var (
		out     Result
		rl      RateLimit
		started time.Time
	)
	cmd := groupCommand(ctx, binary, cpu, args...)
	cmd.Dir = dir
	cmd.Env = env
	content := make([]map[string]string, 0, len(blocks))
	for _, b := range blocks {
		content = append(content, map[string]string{"type": "text", "text": b})
	}
	in, err := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}}, json.Deterministic(true))
	if err != nil {
		return out, rl, started, fmt.Errorf("encode prompt: %w", err)
	}
	cmd.Stdin = bytes.NewReader(append(in, '\n'))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 5 * time.Second
	started = time.Now()
	runErr := cmd.Run()
	if cmd.Process != nil {
		// security: pgid reuse is not a practical risk here. The group can only
		// be reused once it is empty and the kernel hands the same number to a
		// new group leader within the microseconds between reaping the CLI and
		// this call (Linux and macOS allocate pids sequentially, so that needs a
		// full pid wraparound in that window). Sweeping is worth it: it kills
		// stray descendants that would otherwise keep running.
		_ = killGroup(cmd.Process.Pid) // reap stray descendants of a finished CLI
	}

	// stream-json: the result is the last line. Each line decodes into a fresh
	// value and only counts if its top-level type matches: json/v2 merges into
	// an existing struct, so fields of an earlier line would otherwise leak
	// into the result, and the substring test alone could match a nested object.
	var lastText string // latest assistant text block: the reply when StopHook ends the round
	for line := range bytes.Lines(stdout.Bytes()) {
		switch {
		case bytes.Contains(line, []byte(`"type":"assistant"`)):
			var a struct {
				Type    string `json:"type"`
				Message struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &a, lenient) == nil && a.Type == "assistant" {
				for _, c := range a.Message.Content {
					if c.Text != "" { // only text blocks have "text"
						lastText = c.Text
					}
				}
			}
		case bytes.Contains(line, []byte(`"type":"result"`)):
			var r Result
			if json.Unmarshal(line, &r, lenient) == nil && r.Type == "result" {
				out = r
			}
		case bytes.Contains(line, []byte(`"type":"rate_limit_event"`)):
			var r struct {
				RateLimit

				Type string `json:"type"`
			}
			if json.Unmarshal(line, &r, lenient) == nil && r.Type == "rate_limit_event" {
				rl = r.RateLimit
			}
		}
	}
	if out.Type != "result" {
		// The CLI's raw output can carry prompt text, target data or paths:
		// keep it in the bridge's own log and give the caller a generic error.
		if runErr != nil {
			log.Printf("claude failed (%v); stderr: %q", runErr, textutil.Truncate(stderr.String(), 2000))

			if ctxErr := ctx.Err(); ctxErr != nil { // killed because the round timed out or was canceled
				return out, rl, started, fmt.Errorf("%w: %w: %w", errClaude, ctxErr, runErr)
			}

			return out, rl, started, fmt.Errorf("%w: %w (details in the bridge log)", errClaude, runErr)
		}
		log.Printf("claude gave no result; stdout: %q", textutil.Truncate(stdout.String(), 2000))

		return out, rl, started, fmt.Errorf("%w (details in the bridge log)", errNoResult)
	}
	if out.Result == "" && !out.IsError {
		// A round ended by StopHook has an empty result: its note was the text
		// written before the tool calls.
		out.Result = lastText
	}

	return out, rl, started, nil
}

// ErrSettingsRejected means the CLI skipped the bridge's --settings, so the
// sandbox (and the rest of the lockdown in it) would silently be off.
var ErrSettingsRejected = errors.New("claude did not accept the bridge's --settings (the sandbox would be off)")

// settingsCheckTimeout bounds CheckSettings (normally about a second).
const settingsCheckTimeout = 2 * time.Minute

// SettingsCheckLog is the debug log CheckSettings has the CLI write.
const SettingsCheckLog = "settings-check.log"

// CheckSettings verifies that the CLI accepts args' --settings. In -p mode an
// invalid setting is skipped silently (verified: no stderr, nothing in the
// stream-json output, exit 0), which would turn the sandbox off without a
// trace; only the debug log records it. With an empty stdin the CLI loads and
// validates its settings, then exits without calling the model (verified), so
// this costs about a second and no tokens. It fails closed: no debug log, or
// any "Invalid setting" line about --settings, is an error.
func CheckSettings(ctx context.Context, binary string, args, env []string, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, settingsCheckTimeout) // startup passes a context without deadline
	defer cancel()
	logPath := filepath.Join(dir, SettingsCheckLog)
	cmd := groupCommand(ctx, binary, time.Minute, append(slices.Clone(args), "--debug-file", logPath)...)
	cmd.Dir, cmd.Env = dir, env
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput() // stdin: /dev/null
	if cmd.Process != nil {
		_ = killGroup(cmd.Process.Pid)
	}
	if err != nil {
		log.Printf("settings check: claude failed (%v); output: %q", err, textutil.Truncate(string(out), 2000))

		return fmt.Errorf("%w: settings check: %w", errClaude, err)
	}
	dbg, err := os.ReadFile(logPath)
	if err != nil {
		return fmt.Errorf("%w: no debug log to verify them: %w", ErrSettingsRejected, err)
	}
	if len(dbg) == 0 {
		return fmt.Errorf("%w: empty debug log, nothing to verify them with", ErrSettingsRejected)
	}
	for line := range bytes.Lines(dbg) {
		if bytes.Contains(bytes.ToLower(line), []byte("invalid setting")) && bytes.Contains(line, []byte("--settings")) {
			return fmt.Errorf("%w: %s", ErrSettingsRejected, textutil.Truncate(string(bytes.TrimSpace(line)), 500))
		}
	}

	return nil
}

// CheckLogin reports the CLI's login state at startup, so a logged-out CLI
// shows up here rather than as a 502 on ARTEX's first round. It returns the
// account's email (never logged) for outbound redaction: with a claude.ai
// login the CLI puts it into every prompt (verified; an apiKeyHelper, i.e.
// -api-key-file, leaves it out).
func CheckLogin(binary string, passEnv []string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := groupCommand(ctx, binary, time.Minute, "auth", "status", "--json")
	cmd.Env = ChildEnv(os.Environ(), false, passEnv)
	out, err := cmd.Output()
	var st struct {
		LoggedIn         bool   `json:"loggedIn"`
		AuthMethod       string `json:"authMethod"`
		SubscriptionType string `json:"subscriptionType"`
		Email            string `json:"email"`
	}
	if json.Unmarshal(out, &st, lenient) != nil {
		log.Printf("WARNING: could not check Claude Code login (%v); run `%s auth status`", err, binary)

		return ""
	}
	if !st.LoggedIn {
		log.Printf("WARNING: Claude Code is not logged in; every round will fail. Run `%s auth login` or use -api-key-file", binary)

		return ""
	}
	log.Printf("Claude Code login: %s (%s)", st.AuthMethod, st.SubscriptionType)
	if st.Email != "" {
		log.Print("WARNING: with this login the CLI puts the account's email address into every prompt, so a model hijacked by target output could try to leak it through a tool call. The bridge redacts it from responses, but not encoded forms; -api-key-file keeps it out of prompts entirely")
	}

	return st.Email
}

// groupCommand runs binary in its own process group, killed as a whole when
// ctx ends: the CLI runs python3 and sandbox helpers as descendants, which a
// plain kill of the CLI would orphan, still running.
//
// It starts through /bin/sh only to apply `ulimit -t`: a CPU-time limit that
// every descendant inherits, including one that leaves the group with
// setsid() (which no group kill reaches), so an escaped busy loop dies
// instead of burning CPU forever. Fail closed: if ulimit fails, nothing runs.
// security: no injection; binary and args are passed as positional
// parameters ("$0" "$@"), never interpolated into the shell string, and the
// only interpolated value is an integer.
func groupCommand(ctx context.Context, binary string, cpu time.Duration, args ...string) *exec.Cmd {
	secs := max(int(cpu.Seconds()), 1)
	script := "ulimit -t " + strconv.Itoa(secs) + ` && exec "$0" "$@"`
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", script, binary}, args...)...) //nolint:gosec // G204: positional args, never interpolated (see above)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid) }

	return cmd
}

// killGroup SIGKILLs process group pgid; a group that is already gone is fine.
func killGroup(pgid int) error {
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}

	return nil
}
