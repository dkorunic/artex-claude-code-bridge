// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

// Command artex-claude-code-bridge exposes an OpenAI-compatible
// /v1/chat/completions endpoint backed by the Claude Code CLI, for use as an
// ARTEX LLM profile (format openai, model claude-code).
//
// Requests that carry tools run in "code mode": Claude Code writes a Python
// script against generated stubs (artex_tools.py) that only record calls. The
// recorded calls are returned as OpenAI tool_calls so ARTEX executes them in
// its own sandbox, behind its scope gate, approval rules and recording proxy.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dkorunic/artex-claude-code-bridge/internal/bridge"
	"github.com/dkorunic/artex-claude-code-bridge/internal/claudecli"
	"github.com/dkorunic/artex-claude-code-bridge/internal/netguard"
)

// Set at build time via -ldflags -X (Taskfile, GoReleaser).
var (
	GitTag    = ""
	GitCommit = ""
	GitDirty  = ""
	BuildTime = ""
)

func versionString() string {
	return fmt.Sprintf("artex-claude-code-bridge %v %v%v, built on %v, with %v",
		strings.TrimSpace(GitTag), strings.TrimSpace(GitCommit), strings.TrimSpace(GitDirty),
		strings.TrimSpace(BuildTime), runtime.Version())
}

func main() {
	var c bridge.Config
	listen := flag.String("listen", "127.0.0.1:9898", "comma-separated listen addresses")
	docker := flag.Bool("docker", true, "also listen on Docker/Podman bridge interface IPs (Linux) and accept their subnets")
	allow := flag.String("allow", "", "extra comma-separated private CIDRs allowed as clients (e.g. 192.168.65.0/24)")
	flag.StringVar(&c.Claude, "claude", "claude", "Claude Code CLI binary")
	flag.StringVar(&c.Model, "model", "sonnet", "model used for model \"claude-code\"")
	flag.StringVar(&c.Effort, "effort", "high", "reasoning effort (low, medium, high, xhigh, max)")
	flag.StringVar(&c.Python, "python", "python3", "Python interpreter Claude Code may run")
	flag.StringVar(&c.WorkRoot, "workdir", "", "parent dir for per-round work dirs (default: OS temp)")
	flag.DurationVar(&c.Timeout, "timeout", 20*time.Minute, "max time per request")
	flag.StringVar(&c.KeyFile, "api-key-file", "", "file holding an Anthropic API key, passed to the CLI via apiKeyHelper (must be under $HOME, which the sandbox hides from the agent)")
	flag.StringVar(&c.DebugDir, "debug-dir", "", "write each round's Claude Code debug log here (contains prompts and tool output)")
	flag.BoolVar(&c.AllowExtraUsage, "allow-extra-usage", false, "keep serving after the subscription switches to paid Extra Usage")
	allowHost := flag.String("allow-host", "", "extra comma-separated hostnames clients may use in the Host header (IPs, localhost and host.docker.internal are always accepted)")
	flag.BoolVar(&c.AllowEnvCredentials, "allow-env-credentials", false, "start even though an Anthropic credential variable (without -api-key-file) or a credential-bearing proxy/base URL is in the environment; the agent's scripts can read them")
	passEnv := flag.String("pass-env", "", "extra comma-separated environment variables to pass to Claude Code and so to the agent's scripts (e.g. AWS_REGION for Bedrock); everything not allowlisted is withheld")
	conc := flag.Int("concurrency", 4, "max concurrent Claude Code processes")
	version := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *version {
		fmt.Println(versionString())
		os.Exit(0)
	}
	log.Print(versionString())
	c.APIKey = os.Getenv("BRIDGE_API_KEY")
	if err := c.CheckAuth(); err != nil {
		log.Fatal(err)
	}
	if err := c.CheckEnvCredentials(); err != nil {
		log.Fatal(err)
	}
	// Absolute paths: the CLI runs with the round dir as its cwd, so a relative
	// -debug-dir would land inside the agent's work dir.
	for _, p := range []*string{&c.WorkRoot, &c.DebugDir} {
		if *p != "" {
			abs, err := filepath.Abs(*p)
			if err != nil {
				log.Fatal(err)
			}
			*p = abs
		}
	}
	c.PassEnv = splitList(*passEnv) // before CheckLogin, which uses it
	if err := bridge.CheckSandboxSupport(runtime.GOOS, exec.LookPath); err != nil {
		log.Fatal(err)
	}
	if err := c.CheckPaths(); err != nil {
		log.Fatal(err)
	}
	c.LogAuth()
	if c.KeyFile == "" { // the API key file authenticates, not the CLI login
		c.RedactEmail = claudecli.CheckLogin(c.Claude, c.PassEnv)
	}
	if err := makePrivateDir(c.DebugDir); err != nil {
		log.Fatal(err)
	}
	c.Concurrency = *conc
	if err := c.CheckLimits(); err != nil {
		log.Fatal(err)
	}
	c.Guard.Docker = *docker
	c.Guard.AllowHosts = splitList(strings.ToLower(*allowHost))
	for _, s := range splitList(*allow) {
		p, err := netip.ParsePrefix(s)
		if err != nil || !p.Masked().Addr().IsPrivate() {
			log.Fatalf("-allow %q: must be a private CIDR (10/8, 172.16/12, 192.168/16, fc00::/7)", s)
		}
		c.Guard.Allow = append(c.Guard.Allow, p.Masked())
	}

	// No Read/WriteTimeout: a round legitimately runs for minutes. IdleTimeout
	// reaps idle keep-alive connections, which would otherwise live forever.
	// Every request context derives from roundsCtx, so cancelling it kills all
	// in-flight rounds (their CLI process groups) at forced shutdown.
	roundsCtx, killRounds := context.WithCancel(context.Background())
	// A private 0700 root for this process's rounds: the sandbox denies
	// reading it as a whole and lets each round read only its own dir inside.
	isoRoot, runRoot, err := makeRunRoot(c.WorkRoot)
	if err != nil {
		log.Fatal(err)
	}
	c.IsolationRoot, c.WorkRoot = isoRoot, runRoot
	b := bridge.New(c)
	// Fail fast: the CLI must accept the sandbox settings before any round.
	if err := b.CheckSandbox(context.Background()); err != nil {
		_ = bridge.RemoveTree(context.Background(), runRoot)
		log.Fatalf("%v; refusing to start", err)
	}
	srv := &http.Server{
		Handler: b.Handler(), ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 64 << 10, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return roundsCtx },
	}
	addrs := strings.Split(*listen, ",")
	explicit := len(addrs)
	if *docker {
		_, port, err := net.SplitHostPort(addrs[0])
		if err != nil {
			log.Fatalf("-listen: %v", err)
		}
		// ponytail: interfaces are read once at startup; a Docker network created
		// later is still accepted as a client subnet, but gets no listener of its
		// own (containers can reach any host bridge IP, e.g. via host-gateway).
		for _, p := range netguard.DockerNets() {
			if !p.Addr().IsLinkLocalUnicast() {
				addrs = append(addrs, net.JoinHostPort(p.Addr().String(), port))
			}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals...)
	var lc net.ListenConfig
	conns := make(chan struct{}, maxConns) // shared by all listeners
	for i, a := range addrs {
		ln, err := lc.Listen(ctx, "tcp", strings.TrimSpace(a))
		if err == nil {
			ln = limitListener(ln, conns)
		}
		if err != nil {
			if i < explicit {
				log.Fatal(err)
			}
			log.Printf("skipping Docker listener: %v", err)

			continue
		}
		log.Printf("listening on %s", ln.Addr())
		go func() {
			if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				log.Fatal(err)
			}
		}()
	}
	log.Printf("model=%q effort=%q docker=%v allow=%v (sandbox always on, settings verified)", c.Model, c.Effort, *docker, c.Guard.Allow)

	<-ctx.Done()
	// A second signal, or the -timeout drain limit, ends the graceful wait.
	// Registered before stop() releases the first handler, so no signal can
	// fall into a gap where the default action would kill the bridge without
	// cleaning up.
	force, stopForce := signal.NotifyContext(context.Background(), shutdownSignals...)
	defer stopForce()
	stop()
	log.Printf("shutting down: waiting up to %s for in-flight rounds (signal again to kill them)", c.Timeout)
	shCtx, cancel := context.WithTimeout(force, c.Timeout)
	defer cancel()
	if err := srv.Shutdown(shCtx); err != nil {
		// Kill the rounds' CLI process groups rather than orphan them: they run
		// in their own process groups, so they won't get the terminal's signal.
		log.Printf("shutdown: %v; killing in-flight rounds", err)
		killRounds()
		drain, cancelDrain := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelDrain()
		if err := srv.Shutdown(drain); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}
	killRounds()
	if err := bridge.RemoveTree(context.Background(), runRoot); err != nil {
		log.Printf("cleanup: %v", err)
	}
}

// makePrivateDir creates dir (if set) with mode 0700, tightening an existing
// one: MkdirAll keeps an existing dir's mode, and debug logs hold every prompt.
func makePrivateDir(dir string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	return os.Chmod(dir, 0o700)
}

// errUnsafeRoot means the isolation root path is not safely ours.
var errUnsafeRoot = errors.New("unsafe isolation root")

// makeRunRoot returns the shared isolation root <workRoot>/artex-bridge-<uid>
// and a fresh run root inside it for this process. The isolation root is
// denied to every agent as a whole (other bridges' rounds and crash
// leftovers included); each round re-allows only its own dir. Run roots of
// processes that no longer exist are removed first.
func makeRunRoot(workRoot string) (string, string, error) {
	if workRoot == "" {
		workRoot = os.TempDir()
	}
	iso := filepath.Join(workRoot, fmt.Sprintf("artex-bridge-%d", os.Getuid()))
	if err := os.MkdirAll(iso, 0o700); err != nil {
		return "", "", err
	}
	// On a shared temp dir another user could pre-create this path: it must be
	// a real directory (not a symlink), owned by us and private.
	st, err := os.Lstat(iso)
	if err != nil {
		return "", "", err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !st.IsDir() || !ok || int(sys.Uid) != os.Getuid() {
		return "", "", fmt.Errorf("%w: %s is not a directory owned by uid %d", errUnsafeRoot, iso, os.Getuid())
	}
	if err := os.Chmod(iso, 0o700); err != nil {
		return "", "", err
	}
	removeStaleRunRoots(iso)
	run, err := os.MkdirTemp(iso, fmt.Sprintf("run-%d-*", os.Getpid()))

	return iso, run, err
}

// removeStaleRunRoots deletes run-<pid>-* dirs whose process is gone (a
// crash or SIGKILL skips the normal cleanup).
func removeStaleRunRoots(iso string) {
	entries, err := os.ReadDir(iso)
	if err != nil {
		return
	}
	for _, e := range entries {
		var pid int
		if _, err := fmt.Sscanf(e.Name(), "run-%d-", &pid); err != nil || pid <= 0 {
			continue
		}
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			_ = bridge.RemoveTree(context.Background(), filepath.Join(iso, e.Name()))
		}
	}
}

// splitList splits a comma-separated flag value, trimming spaces and
// dropping empty items.
func splitList(v string) []string {
	var out []string
	for item := range strings.SplitSeq(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}

	return out
}

// shutdownSignals start the graceful shutdown (the second one forces it).
// SIGHUP and SIGQUIT too: their default action would exit without killing
// the rounds' process groups or removing the run root.
var shutdownSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}

// maxConns caps open client connections across all listeners, so peers that
// can reach the bridge can't exhaust file descriptors (before auth, too).
const maxConns = 256

// limitListener makes ln wait for a free slot in sem before accepting.
func limitListener(ln net.Listener, sem chan struct{}) net.Listener {
	return &limitedListener{Listener: ln, sem: sem}
}

type limitedListener struct {
	net.Listener

	sem chan struct{}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	l.sem <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.sem

		return nil, err
	}

	return &limitedConn{Conn: c, release: func() { <-l.sem }}, nil
}

type limitedConn struct {
	net.Conn

	release func()
	once    sync.Once
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)

	return err
}
