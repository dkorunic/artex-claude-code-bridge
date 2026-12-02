// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package bridge

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dkorunic/artex-claude-code-bridge/internal/claudecli"
	"github.com/dkorunic/artex-claude-code-bridge/internal/codemode"
	"github.com/dkorunic/artex-claude-code-bridge/internal/openai"
	"github.com/dkorunic/artex-claude-code-bridge/internal/textutil"
)

type result struct {
	content    string
	calls      []openai.ToolCall
	usage      openai.Usage
	cacheWrite int // prompt tokens written to the cache (Responses usage only)
}

// complete runs one Claude Code round for the request.
func (c *Server) complete(ctx context.Context, model string, req *openai.ChatRequest) (result, error) {
	queued := time.Now()
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return result{}, ctx.Err()
	}
	// A round waiting for a free slot waits a whole round of another request:
	// often the largest hidden latency, and the signal to raise -concurrency.
	wait := time.Since(queued)
	if wait > time.Second {
		log.Printf("round waited %s for a free slot (-concurrency %d is fully used)", wait.Round(time.Second), cap(c.sem))
	}
	if until := c.overageUntil.Load(); !c.AllowExtraUsage && time.Now().Unix() < until {
		return result{}, &httpError{code: http.StatusTooManyRequests, msg: fmt.Sprintf(
			"subscription limit reached and the account switched to paid Extra Usage; refusing rounds until %s (run with -allow-extra-usage to continue)",
			time.Unix(until, 0).Format(time.RFC3339))}
	}

	slot := c.takeSlot(codemode.ConversationNonce(req.Messages))
	defer c.releaseSlot(slot) // deferred first, so it runs after the cleanup below
	dir, session, err := c.roundDir(ctx, slot)
	if err != nil {
		return result{}, err
	}
	defer func() {
		// Not canceled with the round: cleanup must run because it was.
		cctx := context.WithoutCancel(ctx)
		if err := RemoveTree(cctx, dir); err != nil {
			log.Printf("cleanup: %v", err)
		}
		removeCLITempDir(cctx, dir)
	}()

	codeMode := len(req.Tools) > 0
	var specs []codemode.Spec
	if codeMode {
		specs = codemode.Specs(req.Tools)
		if err := codemode.WriteFiles(dir, specs); err != nil {
			return result{}, err
		}
	}

	if err := c.CheckSandbox(ctx); err != nil {
		return result{}, err
	}
	opts := c.options(dir)
	opts.SessionID = session
	args, err := opts.Args(model, codeMode)
	if err != nil {
		return result{}, err
	}
	if c.DebugDir != "" {
		args = append(args, "--debug-file", filepath.Join(c.DebugDir, time.Now().Format("20060102-150405")+"-"+textutil.RandHex(3)+".log"))
	}
	blocks, err := codemode.BuildPrompt(req, specs, c.Python)
	if err != nil {
		return result{}, &httpError{code: http.StatusBadRequest, msg: err.Error()}
	}
	out, rl, start, runErr := claudecli.Run(ctx, c.Claude, c.Timeout, args, c.childEnv(), dir, blocks)
	if len(rl.Info.Windows) > 0 {
		var ws []string
		for name, w := range rl.Info.Windows {
			ws = append(ws, fmt.Sprintf("%s=%.0f%%", name, w.Utilization*100))
		}
		slices.Sort(ws)
		log.Printf("plan usage: %s", strings.Join(ws, " "))
	}
	if rl.Info.IsUsingOverage {
		// The event comes from an accepted request: this round is already billed.
		until := rl.Info.ResetsAt
		if until <= time.Now().Unix() {
			until = time.Now().Add(time.Hour).Unix()
		}
		c.raiseOverage(until)
		if c.AllowExtraUsage {
			log.Print("WARNING: this round was billed to Extra Usage (paid overage); continuing because of -allow-extra-usage")
		} else {
			log.Printf("WARNING: this round was billed to Extra Usage (paid overage); refusing further rounds until %s (-allow-extra-usage to continue)",
				time.Unix(until, 0).Format(time.RFC3339))
		}
	}
	if runErr != nil {
		return result{}, runErr
	}
	if out.IsError {
		return result{}, claudeError(out.APIStatus, out.Result)
	}

	res := result{content: strings.TrimSpace(out.Result)}
	if req.WantsJSON() {
		res.content = codemode.StripFence(res.content)
	}
	res.usage.PromptTokens = out.Usage.Input + out.Usage.CacheCreation + out.Usage.CacheRead
	res.usage.CompletionTokens = out.Usage.Output
	res.usage.TotalTokens = res.usage.PromptTokens + res.usage.CompletionTokens
	res.usage.PromptTokensDetails.CachedTokens = out.Usage.CacheRead
	res.cacheWrite = out.Usage.CacheCreation
	if codeMode {
		offered := map[string]bool{}
		for _, s := range specs {
			offered[s.Name] = true
		}
		if res.calls, err = codemode.ReadCalls(ctx, filepath.Join(dir, "calls.jsonl"), offered); err != nil {
			return result{}, err
		}
		if req.ParallelToolCalls != nil && !*req.ParallelToolCalls && len(res.calls) > 1 {
			log.Printf("parallel_tool_calls=false: kept the first of %d queued calls", len(res.calls))
			res.calls = res.calls[:1]
		}
	}
	redactOutbound(&res, codemode.ConversationNonce(req.Messages), c.email)
	// Where the time went: queue = waiting for a -concurrency slot, api = model
	// calls, overhead = everything else in the CLI (boot, tools, sandbox).
	wall := time.Since(start)
	api := time.Duration(out.APIMs) * time.Millisecond
	log.Printf("round done in %s (queue %s, api %s, overhead %s): model=%s tools=%d calls=%d in=%d (cache read %d, write %d) out=%d",
		(wait + wall).Round(100*time.Millisecond), wait.Round(100*time.Millisecond), api.Round(100*time.Millisecond),
		max(wall-api, 0).Round(100*time.Millisecond), model, len(req.Tools), len(res.calls),
		res.usage.PromptTokens, out.Usage.CacheRead, out.Usage.CacheCreation, res.usage.CompletionTokens)

	return res, nil
}

// options are the CLI options for a round (or check) working in dir.
func (c *Server) options(dir string) claudecli.Options {
	return claudecli.Options{
		Effort: c.Effort, Python: c.Python, KeyFile: c.KeyFile,
		DenyRead: c.denyRead, AllowRead: []string{realPath(dir)},
	}
}

func (c *Server) childEnv() []string {
	return claudecli.ChildEnv(os.Environ(), c.KeyFile != "", c.PassEnv)
}

// errSandboxUnverified is what a client sees when the settings check fails.
var errSandboxUnverified = &httpError{
	code: http.StatusServiceUnavailable,
	msg:  "claude: the sandbox settings could not be verified, so no round runs (details in the bridge log)",
}

// CheckSandbox makes sure the CLI accepts the round's sandbox settings
// (claudecli.CheckSettings), so no round ever runs with them silently
// skipped. It runs once per CLI binary: again whenever the resolved binary
// changes (an upgrade could rename or retype a setting), and on every call
// while the binary can't be identified.
func (c *Server) CheckSandbox(ctx context.Context) error {
	fp := cliFingerprint(c.Claude)
	ok := func() bool {
		p := c.verified.Load()

		return fp != "" && p != nil && *p == fp
	}
	if ok() {
		return nil
	}
	c.verifyMu.Lock()
	defer c.verifyMu.Unlock()
	if ok() {
		return nil
	}
	dir, err := os.MkdirTemp(c.WorkRoot, "artex-check-*")
	if err != nil {
		return err
	}
	defer func() { _ = RemoveTree(context.WithoutCancel(ctx), dir) }()
	args, err := c.options(dir).Args(c.Model, true) // code mode: the full lockdown
	if err != nil {
		return err
	}
	if err := claudecli.CheckSettings(ctx, c.Claude, args, c.childEnv(), dir); err != nil {
		if ctx.Err() != nil { // the request ended, not the check: let the next one retry
			return ctx.Err()
		}
		log.Printf("sandbox check failed, refusing rounds: %v", err)

		return errSandboxUnverified
	}
	c.verified.Store(&fp)

	return nil
}

// cliFingerprint identifies the CLI binary that would run: resolved path,
// size and modification time, or "" if it can't be found.
func cliFingerprint(binary string) string {
	p, err := exec.LookPath(binary)
	if err != nil {
		return ""
	}
	if p, err = filepath.EvalSymlinks(p); err != nil {
		return ""
	}
	st, err := os.Stat(p)
	if err != nil {
		return ""
	}

	return fmt.Sprintf("%s|%d|%d", p, st.Size(), st.ModTime().UnixNano())
}

// raiseOverage extends the Extra Usage block to until, never shortening it: a
// later event with an earlier reset time must not reopen the gate early.
func (c *Server) raiseOverage(until int64) {
	for {
		cur := c.overageUntil.Load()
		if until <= cur || c.overageUntil.CompareAndSwap(cur, until) {
			return
		}
	}
}

// redactOutbound removes the conversation nonce from what goes back to the
// client: assistant text and queued call arguments. A hijacked model told to
// leak it (e.g. into a command aimed at a target) would hand an attacker the
// key to forging prompt headings and markers. Calls whose arguments stop
// being valid JSON after redaction are dropped. email (if set) is the CLI
// login's address, which the CLI puts into every prompt: it is removed the
// same way. Arguments are already unescaped (canonicalJSON), so \u0040 can't
// hide it; deliberately encoded forms (base64, split) still can.
func redactOutbound(res *result, nonce string, email *regexp.Regexp) {
	redact := func(s string) string {
		s = codemode.Redact(s, nonce)
		if email != nil {
			s = email.ReplaceAllLiteralString(s, "[redacted]")
		}

		return s
	}
	res.content = redact(res.content)
	calls := res.calls[:0]
	for _, tc := range res.calls {
		args := redact(tc.Function.Arguments)
		if args != tc.Function.Arguments && !jsontext.Value(args).IsValid() {
			log.Printf("dropped call to %q: arguments carried a redacted secret", textutil.Truncate(tc.Function.Name, 80))

			continue
		}
		tc.Function.Arguments = args
		calls = append(calls, tc)
	}
	res.calls = calls
}

// RemoveTree removes dir even when the agent made entries unremovable
// (chmod 0, or chflags uchg on macOS: both allowed in its sandboxed work dir,
// verified). On failure it clears the immutable flag (macOS, no symlinks
// followed) and restores owner permissions through os.Root (no symlink can
// escape dir), then retries.
func RemoveTree(ctx context.Context, dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	// Each lock can block undoing the other: chflags -R can't descend into a
	// chmod 0 dir, and chmod fails on an immutable dir. So alternate.
	unflag := func() {
		if runtime.GOOS == "darwin" {
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			_ = exec.CommandContext(ctx, "/usr/bin/chflags", "-R", "nouchg", dir).Run()
		}
	}
	unflag()
	if root, err := os.OpenRoot(dir); err == nil {
		_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = root.Chmod(p, 0o700)
			}

			return nil
		})
		_ = root.Close()
	}
	unflag()

	return os.RemoveAll(dir)
}

// cliTempDirs are the per-session dirs the CLI makes under <tmp>/claude-<uid>/
// for a round (named after the round's real path with "/" as "-").
func cliTempDirs(roundDir string) []string {
	slug := strings.ReplaceAll(realPath(roundDir), "/", "-")
	if !strings.Contains(slug, "artex-round-") {
		return nil
	}
	var dirs []string
	for _, root := range cliTempRoots() {
		dirs = append(dirs, filepath.Join(root, slug))
	}

	return dirs
}

// removeCLITempDir removes the round's dirs under <tmp>/claude-<uid>/. Best
// effort: a name mismatch only leaves them behind.
func removeCLITempDir(ctx context.Context, roundDir string) {
	for _, d := range cliTempDirs(roundDir) {
		_ = RemoveTree(ctx, d)
	}
}

// takeSlot reserves a work-dir slot, preferring the conversation's own (from
// its nonce), so its consecutive rounds reuse one path. The caller holds
// c.sem, so a slot is free; -1 (never expected) means a random dir.
func (c *Server) takeSlot(nonce string) int {
	pref := 0
	if nonce != "" && len(c.slotBusy) > 0 { // the nonce is hex: 16 buckets is plenty for -concurrency
		pref = max(strings.IndexByte("0123456789abcdef", nonce[0]), 0) % len(c.slotBusy)
	}
	c.slotMu.Lock()
	defer c.slotMu.Unlock()
	for i := range c.slotBusy {
		if s := (pref + i) % len(c.slotBusy); !c.slotBusy[s] {
			c.slotBusy[s] = true

			return s
		}
	}

	return -1
}

func (c *Server) releaseSlot(s int) {
	if s < 0 {
		return
	}
	c.slotMu.Lock()
	c.slotBusy[s] = false
	c.slotMu.Unlock()
}

// roundDir makes the round's work dir and picks its CLI session ID. The CLI
// writes both (cwd, sandbox paths, its session temp dir, a hash of the
// settings) into a sandbox note it places after the conversation, where its
// cache marker sits: a random dir and session per round re-wrote ~3.4k tokens
// of cache every round (measured; a fixed path plus session ID writes 0).
// So each slot reuses one path and session ID, but only as a freshly created
// dir with no CLI temp dir left from an earlier round; otherwise the round
// gets a random dir and session: a cache miss, never another round's files.
func (c *Server) roundDir(ctx context.Context, slot int) (string, string, error) {
	if slot >= 0 {
		dir := filepath.Join(c.WorkRoot, "artex-round-slot"+strconv.Itoa(slot))
		_ = RemoveTree(ctx, dir) // normally already gone: the last round's cleanup
		removeCLITempDir(ctx, dir)
		gone := true
		for _, d := range cliTempDirs(dir) {
			if _, err := os.Lstat(d); !errors.Is(err, fs.ErrNotExist) {
				gone = false
			}
		}
		if gone && os.Mkdir(dir, 0o700) == nil {
			return dir, c.sessions[slot], nil
		}
		log.Printf("work-dir slot %d is not clean; this round uses a random dir (prompt cache miss)", slot)
	}
	dir, err := os.MkdirTemp(c.WorkRoot, "artex-round-*")

	return dir, "", err
}
