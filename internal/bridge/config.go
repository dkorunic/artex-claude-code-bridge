// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

// Package bridge serves the OpenAI-compatible API: it validates requests,
// runs one Claude Code round per completion and translates the result.
package bridge

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dkorunic/artex-claude-code-bridge/internal/claudecli"
	"github.com/dkorunic/artex-claude-code-bridge/internal/netguard"
	"github.com/dkorunic/artex-claude-code-bridge/internal/textutil"
)

var (
	ErrConfig    = errors.New("invalid configuration")
	ErrUnderHome = errors.New("is under $HOME, which the sandbox hides from the agent")
)

// Config is the bridge's settings, filled from flags.
type Config struct {
	Claude, Model, Effort, Python, WorkRoot, APIKey string
	KeyFile, DebugDir                               string
	IsolationRoot                                   string // shared parent of all bridges' run roots; denied to agents
	RedactEmail                                     string // the CLI login's email, removed from responses (see redactOutbound)
	PassEnv                                         []string
	Guard                                           netguard.Guard
	Timeout                                         time.Duration
	Concurrency                                     int
	AllowEnvCredentials                             bool
	AllowExtraUsage                                 bool
}

// Server serves the OpenAI-compatible API for one Config, holding the
// runtime state shared by all requests.
type Server struct { // betteralign:ignore (embedded Config stays first)
	Config

	sem          chan struct{}
	verified     atomic.Pointer[string] // fingerprint of the CLI whose settings passed CheckSandbox
	verifyMu     sync.Mutex
	overageUntil atomic.Int64 // unix time; Extra Usage seen, rounds refused until then
	inflight     atomic.Int64 // requests being read, queued or run
	denyRead     []string     // extra sandbox read denials, see denyReadPaths
	slotMu       sync.Mutex
	slotBusy     []bool   // work-dir slots in use, one per -concurrency slot (see roundDir)
	sessions     []string // fixed CLI session ID per slot
	email        *regexp.Regexp
}

// New returns a Server for cfg, allowing cfg.Concurrency parallel rounds.
func New(cfg Config) *Server {
	sessions := make([]string, cfg.Concurrency)
	for i := range sessions {
		h := textutil.RandHex(16) // a v4 UUID, as --session-id requires
		sessions[i] = h[:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:]
	}

	s := &Server{
		Config: cfg, sem: make(chan struct{}, cfg.Concurrency), denyRead: denyReadPaths(cfg),
		slotBusy: make([]bool, cfg.Concurrency), sessions: sessions,
	}
	if cfg.RedactEmail != "" {
		// (?i) folds case on the original text: no offsets from a lowered copy.
		s.email = regexp.MustCompile("(?i)" + regexp.QuoteMeta(cfg.RedactEmail))
	}

	return s
}

// denyReadPaths are the paths, beyond $HOME, that no round's agent may read:
//   - WorkRoot, the private per-process root holding every round's work dir
//     (each round re-allows only its own dir, so it can't read the others);
//   - DebugDir, whose logs hold every conversation's prompts;
//   - CLAUDE_CONFIG_DIR, which holds the CLI's credentials when it lives
//     outside $HOME (containers often put it in /opt or /config).
//
// Only the sandboxed Bash is restricted: the CLI itself still reads its
// config and writes the debug logs.
func denyReadPaths(cfg Config) []string {
	var deny []string
	roots := []string{cfg.IsolationRoot} // contains WorkRoot, the run root
	if cfg.IsolationRoot == "" {
		roots = []string{cfg.WorkRoot}
	}
	for _, p := range append(roots, append(cliTempRoots(), cfg.DebugDir, os.Getenv("CLAUDE_CONFIG_DIR"))...) {
		if p != "" {
			deny = append(deny, realPath(p))
		}
	}

	return deny
}

// cliTempRoots are where the CLI keeps per-session temp dirs
// (<tmp>/claude-<uid>/<slug>/<session>/tasks). It can hold other Claude Code
// sessions' files, so agents may not read it (verified: the round still works
// with it denied, each round re-allows only its own work dir).
func cliTempRoots() []string {
	uid := fmt.Sprintf("claude-%d", os.Getuid())
	roots := []string{filepath.Join(os.TempDir(), uid)}
	if t := filepath.Join("/tmp", uid); t != roots[0] {
		roots = append(roots, t)
	}

	return roots
}

// realPath is p made absolute with symlinks resolved (macOS /tmp is really
// /private/tmp), because the sandbox matches real paths. For a path that
// doesn't exist yet, the longest existing prefix is resolved and the rest
// re-appended, so a symlinked parent still resolves.
func realPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	rest := ""
	for {
		if rp, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(rp, rest)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(p, rest)
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// urlVars are allowlisted child-environment variables that hold a URL, which
// may embed credentials (user:pass@).
var urlVars = []string{"ANTHROPIC_BASE_URL", "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"}

// CheckEnvCredentials fails closed on credentials the agent would see: the
// CLI passes its environment to the agent's scripts. That covers an Anthropic
// credential variable used without -api-key-file, and a credential embedded in
// an allowlisted URL. -allow-env-credentials accepts that exposure
// explicitly.
func (c *Config) CheckEnvCredentials() error {
	if c.AllowEnvCredentials {
		return nil
	}
	if c.KeyFile == "" {
		for _, v := range claudecli.CredVars {
			if os.Getenv(v) != "" {
				return fmt.Errorf("%w: %s is set, and the agent's scripts would see it; put the key in a file and use -api-key-file, or accept the exposure with -allow-env-credentials",
					ErrConfig, v)
			}
		}
	}
	// Fail closed: any "@" (userinfo in every spelling, including scheme-less
	// user:pass@host) or anything Go can't parse. Node's URL parser, which
	// the CLI uses, accepts forms Go rejects (stray CR, spaces, raw %), with
	// their credentials.
	for _, v := range urlVars {
		val := strings.TrimSpace(os.Getenv(v))
		if val == "" {
			continue
		}
		if _, err := url.Parse(val); err != nil || strings.Contains(val, "@") {
			return fmt.Errorf("%w: %s contains credentials or can't be parsed, and the agent's scripts would see it; use a proxy/gateway without embedded credentials, or accept the exposure with -allow-env-credentials",
				ErrConfig, v)
		}
	}

	return nil
}

// CheckLimits rejects settings with which the bridge would start but not
// work: -concurrency 0 makes every request a 429 (a negative one panics), and
// a sub-second -timeout times every round out.
func (c *Config) CheckLimits() error {
	if c.Concurrency < 1 {
		return fmt.Errorf("%w: -concurrency must be at least 1", ErrConfig)
	}
	if c.Timeout < time.Second {
		return fmt.Errorf("%w: -timeout must be at least 1s", ErrConfig)
	}

	return nil
}

// MinAPIKeyLen is the shortest accepted BRIDGE_API_KEY.
const MinAPIKeyLen = 16

// CheckAuth requires a bearer key on every listener, loopback included: on
// Docker Desktop, rootless Podman or an SSH port forward, any container or
// remote peer arrives as 127.0.0.1, so loopback proves nothing about who is
// calling (including, via a prompt-injected target, ARTEX's own tool sandbox).
func (c *Config) CheckAuth() error {
	if len(c.APIKey) < MinAPIKeyLen {
		return fmt.Errorf("%w: BRIDGE_API_KEY must be set to at least %d characters (e.g. `openssl rand -hex 32`); ARTEX sends it as the profile's API key",
			ErrConfig, MinAPIKeyLen)
	}

	return nil
}

// pythonRe is what -python may contain: it is copied into the permission
// rule Bash(<python> round.py), where a space, parenthesis or comma would
// change which commands the rule allows.
var pythonRe = regexp.MustCompile(`^[A-Za-z0-9_./+-]+$`)

// CheckPaths makes sure the sandbox's "deny reading $HOME" rule hides the API
// key file from the agent without also hiding its work dir or interpreter.
// It also makes -claude and -python absolute when they are paths: every CLI
// and every script runs with the round's work dir as its cwd, where a
// relative path would resolve to something else, or to nothing.
func (c *Config) CheckPaths() error {
	if !pythonRe.MatchString(c.Python) || strings.HasPrefix(c.Python, "-") {
		return fmt.Errorf("%w: -python %q: only letters, digits and _ . / + - are allowed", ErrConfig, c.Python)
	}
	for _, p := range []*string{&c.Claude, &c.Python} {
		if strings.ContainsRune(*p, '/') {
			abs, err := filepath.Abs(*p)
			if err != nil {
				return fmt.Errorf("%w: %q: %w", ErrConfig, *p, err)
			}
			*p = abs
		}
	}
	if c.KeyFile != "" {
		abs, err := filepath.Abs(c.KeyFile)
		if err != nil || strings.ContainsRune(abs, '\'') {
			return fmt.Errorf("%w: -api-key-file %q: invalid path", ErrConfig, c.KeyFile)
		}
		if _, err := os.Stat(abs); err != nil {
			return fmt.Errorf("-api-key-file: %w", err)
		}
		c.KeyFile = abs
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("sandbox needs $HOME: %w", err)
	}
	under := func(p string) bool {
		p = realPath(p)
		for _, h := range []string{home, realPath(home)} {
			if rel, err := filepath.Rel(h, p); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
				return true
			}
		}

		return false
	}
	work := c.WorkRoot
	if work == "" {
		work = os.TempDir()
	}
	if under(work) {
		return fmt.Errorf("%w: work dir %s %w; use -workdir outside it", ErrConfig, work, ErrUnderHome)
	}
	py, err := exec.LookPath(c.Python)
	if err != nil {
		return fmt.Errorf("-python: %w", err)
	}
	if under(py) {
		return fmt.Errorf("%w: -python %s %w; use a system or Homebrew python", ErrConfig, py, ErrUnderHome)
	}
	if c.KeyFile != "" && !under(c.KeyFile) {
		return fmt.Errorf("%w: -api-key-file must be under $HOME (%s) so the sandbox hides it from the agent", ErrConfig, home)
	}

	return nil
}

// ErrNoSandbox means this host can't run Claude Code's OS sandbox.
var ErrNoSandbox = errors.New("the Claude Code OS sandbox is unavailable")

// CheckSandboxSupport makes sure the OS sandbox can run here, so the bridge
// refuses to start instead of failing every round: Seatbelt (sandbox-exec)
// on macOS, bubblewrap and socat on Linux, nothing elsewhere. The CLI's own
// failIfUnavailable is the backstop for anything this misses.
func CheckSandboxSupport(goos string, lookPath func(string) (string, error)) error {
	var need []string
	switch goos {
	case "darwin":
		need = []string{"sandbox-exec"}
	case "linux":
		need = []string{"bwrap", "socat"}
	default:
		return fmt.Errorf("%w: no OS sandbox on %s (macOS and Linux only)", ErrNoSandbox, goos)
	}
	for _, n := range need {
		if _, err := lookPath(n); err != nil {
			return fmt.Errorf("%w: %s not found (Linux: install bubblewrap and socat): %w", ErrNoSandbox, n, err)
		}
	}

	return nil
}

// LogAuth logs how the CLI will authenticate, warning about subscription
// logins, credentials visible to the agent and a redirected ANTHROPIC_BASE_URL.
func (c *Config) LogAuth() {
	if u := os.Getenv("ANTHROPIC_BASE_URL"); u != "" {
		shown := "(unparseable)"
		if pu, err := url.Parse(strings.TrimSpace(u)); err == nil {
			shown = pu.Scheme + "://" + pu.Host // never userinfo, path or query (tokens hide there)
		}
		log.Printf("WARNING: ANTHROPIC_BASE_URL=%q redirects every Claude Code call to that endpoint", shown) //nolint:gosec // G706: %q escapes newlines and control characters
	}
	inEnv := slices.ContainsFunc(claudecli.CredVars, func(v string) bool { return os.Getenv(v) != "" })
	switch {
	case c.KeyFile != "":
		log.Printf("auth: Anthropic API key from %s via apiKeyHelper", c.KeyFile)
	case inEnv:
		log.Printf("WARNING: an Anthropic credential (%s) is in the environment, and Claude Code passes it to the agent's scripts; prefer -api-key-file", strings.Join(claudecli.CredVars, "/"))
	default:
		log.Print("WARNING: no Anthropic API key configured, so the CLI uses its signed-in subscription (OAuth) login. " +
			"Claude Code's terms reserve that login for ordinary Claude Code use and expect products and services to use an API key (-api-key-file). " +
			"See https://code.claude.com/docs/en/legal-and-compliance")
	}
}
