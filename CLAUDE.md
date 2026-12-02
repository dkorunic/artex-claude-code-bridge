# CLAUDE.md

Go bridge: OpenAI-compatible `/v1/chat/completions` and `/v1/responses` endpoints that run the
Claude Code CLI (`claude -p`) per request, used as the LLM for the ARTEX
autonomous pentest platform. See README.md for usage. Stdlib only; keep it that way.

## Commands

```sh
task build                         # fmt (gci, gofumpt, go fix, betteralign -apply) + static build with version ldflags
task test                          # test uses a fake `claude` shell script + real python3
task lint                          # golangci-lint (.golangci.yml, default: all)
goreleaser release --snapshot --clean   # local release dry run (linux/darwin, amd64/arm64 only)
./artex-claude-code-bridge -listen 127.0.0.1:9899 -model haiku -effort low   # cheap live smoke test
```

`betteralign -apply` reorders struct fields, so composite literals must use
named fields. It skips a struct with a positional literal, and a reorder of
same-typed fields would silently swap them. It exits 3 when it changes
something, so rerun `task build` after a reorder.

## Layout

Dependencies only point downwards in this list (no import cycles):

- `main.go`: flags, startup checks, listeners, graceful shutdown, and the
  version variables that `-ldflags -X main.GitTag=…` sets.
- `internal/bridge`: `Config` (settings) and `Server` (plus runtime state:
  the `-concurrency` semaphore and the Extra Usage gate). `Handler`, `serve`
  (the request path both APIs share, SSE keepalives included), the per-API
  `apiFormat`s (`chatFormat`; `responsesFormat` in `responses.go`), and
  `complete` (one round). `/v1/responses` is converted to a `ChatRequest`
  (`openai.ResponsesRequest.ToChat`) before validation, so every invariant
  below covers it unchanged; it is stateless (`previous_response_id` → 400). Also `CheckPaths`,
  `LogAuth`, and the HTTP error mapping (`claudeError`).
- `internal/claudecli`: everything about the `claude` process.
  - `Options.Args`: the lockdown flags; `testdata/cliargs.golden.json` pins them.
  - `ChildEnv`: the child environment.
  - `Run`: stdin stream-json, exec, and parsing the result and rate-limit lines.
  - `CheckLogin`.
- `internal/codemode`: tool `Specs` and Python identifiers, `WriteFiles`
  (`tools.json` plus the embedded `artex_tools.py`), `ReadCalls`, and
  `BuildPrompt` with its per-conversation nonce. `artex_tools.py` builds one
  function per tool, validates calls against the JSON Schema and appends them
  to `calls.jsonl`. It never executes anything.
- `internal/netguard`: `Guard.ClientAllowed` (loopback, cached Docker bridges,
  `-allow`), `Guard.BrowserCheck`, and `DockerNets`.
- `internal/openai`: the wire types and `ContentText`.
- `internal/textutil`: `Truncate` and `RandHex`.

## JSON: encoding/json/v2 only

The project uses `encoding/json/v2` and `encoding/json/jsontext` only, with
no v1 imports, including in tests. v2 differs from v1 in ways the code depends
on:

- **Map key order:** v2 doesn't sort map keys. Pass `json.Deterministic(true)`
  wherever output must be stable: the CLI `--settings` (golden test),
  canonical arguments, responses.
- **Invalid UTF-8:** v2 rejects invalid UTF-8 and lone surrogates. External
  input (requests, CLI output) is read with `openai.Lenient` or
  `claudecli.lenient` (`AllowInvalidUTF8`), because relayed target output can
  contain them (`TestRequestJSONv2Semantics`).
- **Duplicate keys:** v2 rejects duplicate object keys; keep that.
- **Exact numbers:** v2 has no `UseNumber`. `canonicalJSON` is one linear
  `Value.Format(jsontext.ReorderRawObjects(true))` pass, so numbers keep their
  exact text (`TestCanonicalJSON`). A recursive unmarshal/marshal per level was
  quadratic in depth: minutes of CPU on an agent-written `calls.jsonl`
  (`TestCanonicalDeepNesting`). Never round-trip arguments through `any`.

## Invariants (security-critical: do not weaken)

- **ARTEX is the only path to a target.** Claude Code is the brain, not the hands.
  Tool calls are recorded and returned; ARTEX executes them behind its scope
  gate, approvals and recording proxy.
- **Lockdown layers in `claudecli.Options.Args`, all required:**
  - `--restricted --strict-mcp-config`: no user plugins, hooks or MCP servers
    (they could reach the network, e.g. Chrome control).
  - `--permission-mode dontAsk` + `--allowedTools "Bash(python3 round.py)",Read,Write`:
    an exact-command allowlist (`claudecli.Script`); anything else is denied
    without prompting. `TestPromptMatchesAllowlist` keeps the prompt's command
    in step with it.
  - `sandbox.autoAllowBashIfSandboxed: false` is **required**. With it unset,
    the CLI auto-approves every sandboxed Bash command and the allowlist is
    never applied (verified: `python3 -c` and other scripts ran).
  - `--disallowedTools networkDeny`: a block list as a second layer.
  - `--settings` sandbox with `network.allowedDomains: []` and
    `filesystem.denyRead: ["~/"]`: the only layer that confines the agent's
    Python, which can read files and reach the network on its own. `Config.CheckPaths`
    keeps the work dir and `python3` outside `$HOME`, and `-api-key-file` inside it.
  - `-python` goes unescaped into `Bash(<python> round.py)`: `CheckPaths`
    allows only `[A-Za-z0-9_./+-]` (no leading `-`), so it can't widen the
    rule, and makes `-python`/`-claude` absolute when they are paths (every
    CLI and script runs with the round's work dir as cwd).
  - Plain (no-tools) requests use `--tools ""`, and get the same sandbox
    settings: the sandbox is **always on** (no flag, no `Options` field).
  - `sandbox.failIfUnavailable: true`: the CLI refuses to start rather than
    run unsandboxed (e.g. Linux without bubblewrap). `CheckSandboxSupport`
    fails startup earlier with a clear message (darwin: `sandbox-exec`;
    linux: `bwrap` + `socat`; other OSes refused).
  - `Server.CheckSandbox` (`claudecli.CheckSettings`, `TestCheckSandboxGate`,
    `TestCheckSettings`): invalid settings are skipped **silently** in
    stream-json `-p` mode (verified: no stderr, nothing on stdout, exit 0),
    which would turn the sandbox off. Only `--debug-file` records it
    (`[ERROR] Invalid setting skipped … --settings (inline JSON): …`). With
    an empty stdin the CLI validates settings and exits without a model call
    (verified, ~1 s, no tokens). `main` runs it before listening (fatal);
    `complete` runs it per round, cached by the CLI binary's resolved
    path+size+mtime, so an upgrade is rechecked. Fails closed: no debug log,
    a rejected `--settings` line or a failing CLI means 503, no round.
    Test fakes answer the probe via `withProbe`/`probeOK`.
  - Reads beyond `$HOME`: `Server.denyRead` (`denyReadPaths`, real paths via
    `realPath`, `TestDenyReadPaths`) adds the per-process private root
    (`main` makes `artex-bridge-*` and sets it as `WorkRoot`), `-debug-dir`
    and `CLAUDE_CONFIG_DIR`. Each round passes `AllowRead` = its own dir.
    Verified live with the bridge's exact argv: a sibling round, the root
    listing and debug logs are blocked; the round's own dir reads and writes.
    `allowRead` overriding a parent `denyRead` is real sandbox behaviour
    (verified). Paths must be resolved, because the sandbox matches real
    paths (`/tmp` is `/private/tmp` on macOS).
  - Writes: the sandbox already confines them to the round's work dir
    (verified: writes to `$HOME` and to `/tmp` outside the work dir are
    blocked), so the agent can't plant e.g. `~/.claude/settings.json` hooks.
- **Verify any change to these flags against the real CLI:** have it run a
  Python script that fetches `https://example.com` and reads `~/.gitconfig`,
  and confirm both are blocked. In `-p` mode, settings that fail validation are silently
  ignored, so a typo in the sandbox JSON fails open.
- `claudecli.Run` decodes each stream-json line into a **fresh** value and
  keeps it only if its top-level `type` matches: json/v2 merges into an
  existing struct, so reusing one let an earlier line's `is_error` leak into
  the result (`TestRunResultNotMerged`).
- **Token cost per round (measured, CLI 2.1.322, haiku):** each API call
  resends the tool definitions (Bash alone, with its sandbox notes, is ~6k
  tokens). `--system-prompt claudecli.SystemPrompt` replaces the ~2.4k default.
  The prompt tells the model to Write and run round.py *in one response*: without
  that it takes 3 calls instead of 2 (21.3k → 16.8k tokens for a small round).
  Edit was dropped from `--tools` (Write suffices). `claudecli.StopHook` (a
  `PostToolUse` hook on Bash in `--settings`) returns `{"continue":false}`
  after a clean script run, so no closing call re-reads the conversation:
  16.8k → 8.2k for a small round, 191k → 95k for a large one. The note is the
  text the model writes *before* its tool calls; with the hook the result
  line's `result` is empty (`terminal_reason: hook_stopped`), so `Run` falls
  back to the latest assistant text. PostToolUse fires only on exit 0
  (verified), and output mentioning "error" keeps the round going, so an
  `ArtexArgError` still gets fixed. The hook runs **outside the sandbox**:
  keep it a fixed command that only reads its stdin. Recheck with a `-claude`
  wrapper that tees stdout and sums the `assistant` lines' `usage`.
- **Stable round paths (`roundDir`, `TestRoundDirSlots`):** the CLI puts a
  ~2k-token "Bash command sandbox" note *after* the conversation, carrying
  its cache marker. That note holds the cwd, the sandbox paths, the session
  ID (in its temp paths) and a hash of `--settings`. With a random dir and
  session per round it re-wrote ~3.4–5k tokens of cache every round. Each
  `-concurrency` slot therefore reuses `artex-round-slot<N>` with a fixed
  per-process `--session-id`. A conversation prefers slot `nonce[0] % N`
  (`takeSlot`). Measured: repeat rounds write 0 and read everything. A slot
  dir is only reused when `os.Mkdir` creates it fresh and its CLI temp dirs
  are gone; otherwise the round falls back to a random dir and session (a
  cache miss, never another round's files). The slot is released *after*
  cleanup (defer order). Found by diffing two rounds' API requests through a
  logging proxy (`ANTHROPIC_BASE_URL`).
- Prompts go via **stdin**, never argv (planner prompts are 70 KB+), as
  `--input-format stream-json`: one user message whose content blocks are
  `codemode.BuildPrompt`'s output. Output is `stream-json`; the bridge reads the
  `"type":"result"` line.
- **Prompt-cache layout (measured; `TestPromptCacheStable` guards it):** the
  stable header (instructions, tool signatures) comes first, then one block per
  message, each rendered only from its own message. Round N+1 must extend round
  N byte for byte. Cache-breaking changes include: anything per-round at the
  top (a random nonce did this), instructions placed after the conversation
  (the CLI's cache marker sits at the end), or flattening the conversation into
  one text block (cache lookups only match at block boundaries). The per-round
  temp cwd is harmless (~400 tokens).
- The nonce is an HMAC of the first two messages with a per-process key:
  stable per conversation. `codemode.defuse` runs on all message text
  (`TestDefuse`):
  - strips Unicode `Cf` (zero-width, bidi) characters;
  - turns **every** `<<` and look-alike (`ltPairs`) into `‹‹`, so no marker
    can be formed in any spelling;
  - strips ignorable characters too: Cf, Mn, Me (combining marks, variation
    selectors, CGJ) and Hangul fillers;
  - turns `ltSingle` pairs and `ltDouble` glyphs (≪ 《 « …) into `‹‹`;
  - redacts the nonce with `Redact`, which folds case and look-alikes
    (`hexFold`: fullwidth, mathematical, Cyrillic, O/o→0, l/I→1). It slides
    a window over decoded runes. **Never** search a transformed copy (e.g.
    `strings.ToLower(text)`) and slice `text` with its offsets: byte lengths
    change (U+212A shrinks, U+023A grows), which once let the nonce survive
    or panicked (`TestRedactLengthChangingRunes`, `TestDefuseLookalikes`).
  - **Login email:** with a claude.ai login (no `-api-key-file`) the CLI
    puts the account's email into every prompt as a `userEmail` reminder.
    Verified through a logging proxy; there is no flag to stop it, and an
    `apiKeyHelper` leaves it out. `CheckLogin` returns it, never logs it, and
    warns. `Config.RedactEmail` → `Server.email` (`(?i)` + `QuoteMeta`, so
    case folds on the original text). `redactOutbound` strips it like the
    nonce. Arguments are unescaped by `canonicalJSON` first, so `@`
    can't hide it. Verified live: a model told to `echo` the email returned
    `[redacted]`.
  - `redactOutbound` also redacts the nonce from the assistant text and
    call arguments returned to the client, so a hijacked model can't hand it
    to a target. Residual risk: a deliberately *encoded* leak (base64, split
    across calls) isn't caught.
  - The header is safe too: schema names and types go through
    `quoteIfOdd`, and descriptions are defused and collapsed to one line.
    `openai.ContentText` decodes non-text JSON content first, so escapes like
    `\u003c` can't hide `<<` (`TestHeaderAndContentEscapes`).

  Every real message heading is `## [<nonce>] …` (`TestForgedHeadings`), and
  the prompt says only such headings start a message. Since data can never
  contain the nonce, data can't forge a heading or close an UNTRUSTED block.
  Labels are bounded (`Truncate` on the name and arguments) because they are
  copied into every message that references them, and `BuildPrompt` enforces
  `MaxPromptBytes`. Labels are built while walking the messages, so a block
  depends only on earlier messages, and a reused `tool_call` ID can't relabel
  an earlier block (`TestLabelsPrefixStable`). `defuse` is
  deterministic: keep it that way, or the prompt cache misses.
- Tool output in prompts stays wrapped in nonce-delimited `UNTRUSTED` markers.
- Child env is built only by `claudecli.ChildEnv` (`TestChildEnv`), as an
  **allowlist**, because the CLI passes its environment on to the agent's
  scripts (verified). What passes:
  - `childEnvAllow` and the `LC_`/`XDG_` prefixes;
  - `CredVars`, but only without `-api-key-file`. `Config.CheckEnvCredentials`
    makes `main` refuse to start with them, or with a `urlVars` URL that
    contains `@` or that Go can't parse, unless `-allow-env-credentials`.
    This fails closed because Node's URL parser (the CLI's) accepts forms Go
    rejects, credentials included. Locale and XDG variables are *exact names*:
    `LC_*`/`XDG_*` prefixes would also pass secrets (e.g. sent via sshd's
    `AcceptEnv LC_*`);
  - the operator's `-pass-env` names.

  `BRIDGE_API_KEY` and `parentSessionVars` (a parent CC session's markers,
  including its messaging socket and token) never pass, even if listed. Then
  `childEnvFixed` is appended. The child CLI sets its own
  `CLAUDECODE`/`CLAUDE_CODE_SESSION_ID` for its subprocesses; that's expected.
  Verified live: the CLI's OAuth login works with the allowlisted env, and a
  canary variable doesn't reach the agent.
- Extra Usage guard (`TestExtraUsageGuard`): a `rate_limit_event` with
  `isUsingOverage` sets `overageUntil` (the window's `resetsAt`), and rounds
  get 429 until then unless `-allow-extra-usage`. `claudecli.CheckLogin` runs
  `claude auth status` at startup; log only `loggedIn`, the auth method and
  the plan type, never the email or org.
- `codemode.ReadCalls` treats `calls.jsonl` as hostile, since the agent can
  create a FIFO or a symlink into `~` there (verified live). It opens with
  `O_NOFOLLOW|O_NONBLOCK`, requires a regular file (fstat after open, so no
  swap race), and caps the file at `MaxCallsBytes` and `MaxCalls` (else
  `ErrBadCalls`, so the round fails). It drops calls to tools that weren't
  offered and arguments that aren't JSON objects, and checks `ctx` per line.
  `canonicalJSON` keeps numbers exact (`TestReadCallsHostile`,
  `TestReadCallsArguments`, `TestCanonicalJSON`).
- Every `claude` process starts through `claudecli.groupCommand`: its own
  process group, SIGKILLed as a whole on cancel, and swept again after the
  CLI exits (`TestProcessGroupKilled`). Request contexts derive from main's
  `roundsCtx`, so forced shutdown kills every round's group. Separate process
  groups don't receive the terminal's Ctrl-C, so this is required.
- Request limits (`bridge/server.go`):
  - The body (`maxBodyBytes`) is read to EOF, then `prescan` checks
    `maxJSONValues`/`maxArrayLen` *before* `json.Unmarshal`, because decoding
    tiny elements costs ~150x the body size.
  - `maxTools` per request; `Specs` de-duplicates linearly.
  - `Concurrency*inflightPerSlot` requests in flight (429).
  - `bodyReadTimeout` to read a body, and `writeTimeout` before every write
    (each SSE event too). A streaming keepalive write that fails cancels the
    round.
  - Limitation: a client that stays connected but stops reading is *not*
    detected. 13-byte keepalives every 15 s never fill the socket buffers,
    so its round runs until it finishes or `-timeout` expires. Detecting it
    would need application-level acks, which SSE doesn't have.
  - `rejectLog` rate-limits pre-auth logging. `main` caps connections
    (`maxConns`, `limitListener`) and headers (`MaxHeaderBytes` 64 KiB).
  - `maxModelLen` bounds the model name (it goes into argv, the log and the
    response). The body (8 MiB) and `MaxPromptBytes` (12 MiB, checked before
    `defuse` expands text) keep per-request memory bounded.
- Every CLI starts as `/bin/sh -c 'ulimit -t N && exec "$0" "$@"'`, with
  arguments positional and never interpolated (`groupCommand`). `RLIMIT_CPU`
  is **per process**: it kills a busy `setsid()` escapee
  (`TestEscapedProcessCPULimited`), but a chain of short-lived forks evades
  it. Memory and process count aren't limited either. Only OS facilities (a
  cgroup via `systemd-run`, a dedicated user) contain those; see README.
- Cleanup goes through `RemoveTree` (`TestRemoveTreeLockedEntries`). The agent
  may `chmod 0` or (macOS) `chflags uchg` entries in its work dir (verified),
  which makes `os.RemoveAll` fail. So it alternates `chflags -R nouchg` (no
  symlinks followed) and `chmod 0700` through `os.Root` (no escape), then
  retries. It takes a context: the round's cleanup passes
  `context.WithoutCancel`, because cleanup must run when the round was
  canceled.
- `cliTempRoots` (`<tmp>/claude-<uid>`, where the CLI keeps per-session temp
  dirs, and which can hold *other* Claude Code sessions' files) is in every
  round's `denyRead`. Verified: rounds still work with it denied.
  `removeCLITempDir` removes the round's empty leftover there.
- Stale-run-root sweep: PIDs aren't comparable across PID namespaces, so two
  bridges sharing a work dir from different containers can delete each other's
  live run roots. Give each its own `-workdir`.
- `main.makeRunRoot`: shared `artex-bridge-<uid>` (verified a real dir owned
  by us, 0700) plus a per-process `run-<pid>-*` inside it. `IsolationRoot` is
  denied to agents as a whole; stale run roots of dead pids are removed at
  startup. `-workdir` and `-debug-dir` are made absolute first (the CLI's cwd
  is the round dir).
- The stub keeps tool functions in `_FUNCS` behind module `__getattr__`, so a
  tool named `open` or `isinstance` can't shadow what the stub uses.
  `stubGlobals` names get a `t_` prefix (`TestStubReservedNames`).
- `clientMessage` decides what a client sees: `httpError` messages, timeout
  and cancel. Everything else becomes generic and is logged in full.
- `BRIDGE_API_KEY` (at least `MinAPIKeyLen` characters) is required on
  **every** listener, loopback included (`Config.CheckAuth`, `TestCheckAuth`).
  On Docker Desktop, rootless Podman or SSH forwards, any container or peer
  arrives as 127.0.0.1. `Handler` skips auth only when `APIKey` is empty,
  which only tests do. `main` never starts that way.
- The Anthropic key goes via `apiKeyHelper` (`cat '<file>'`); the CLI runs the
  helper outside the sandbox.
- `Guard.BrowserCheck` (`TestBrowserCheck`) runs before auth. It refuses any
  `Origin` header (403), POSTs that aren't `application/json` (415), and
  `Host` names other than IPs, localhost, host.docker.internal or
  `-allow-host` (403, DNS rebinding). Keep all three: a browser can send
  `text/plain` "simple" POSTs to 127.0.0.1 with no preflight.
- `cachedDockerNets` (5s TTL) returns a **shared** slice: never append to or
  modify it, because `Guard.ClientAllowed` scans it concurrently (`go test -race`).
- Round log splits the time into queue (waiting for a `-concurrency` slot),
  api (`duration_api_ms`) and overhead (CLI boot, tools, sandbox). Measured on
  Haiku: ~0.6 s boot plus ~0.3 s tools against ~3 s of API per round. The
  Go-side prep is ~6.6 ms for a 1 MB conversation, so don't optimise Go code
  for latency. `http.Server` has only ReadHeaderTimeout and IdleTimeout,
  because rounds run for minutes.
- **Network exposure:** bind only to loopback and Docker/Podman bridge IPs
  (`DockerNets`). `Guard.ClientAllowed` admits loopback, or *private* addresses in a
  bridge subnet or `-allow`. Public addresses are refused unconditionally, and
  `-allow` rejects non-private CIDRs. `TestClientAllowed` covers this; keep it passing.
- `apiKeyHelper` quotes the key-file path itself (`shellQuote`,
  `TestShellQuote`) instead of relying on `CheckPaths`.
- A failed CLI's raw stdout and stderr go only to the bridge log; the client
  gets a generic error (`TestCLIFailureNotLeaked`).
- Request `model` is validated by `modelRe` before reaching argv (no leading `-`).

## Behavioural details the prompt relies on

- Round loop: queue this round, see results next round, never record facts
  about results not yet seen. Changing this wording caused the "0 commands
  executed" failure described in the ARTEX article.
- Duplicate calls (same name + canonical JSON args) are dropped **within a
  round** only, because the model reruns its whole script after an `ArtexArgError`.
- Call IDs are random (`call_<hex>`), never sequential per round.
- Claude's final text becomes `content`; `finish_reason` is `tool_calls` if any were recorded.
- `tool_choice: "none"` clears `req.Tools`, giving plain mode; any other value runs code mode.
- Graceful shutdown: the first SIGINT/SIGTERM drains in-flight rounds (up to
  `-timeout`). A second signal, or the end of the drain, cancels `roundsCtx`,
  which kills every round's process group, then drains again for up to 15 s.
- `claudeError` maps the result's `api_error_status` and message to an HTTP
  status: 429 for rate or usage limits, 503 for overload (both with
  Retry-After), 400 for an unknown model, 502 otherwise. The client gets a
  **fixed** message per class. The CLI's text (auth state, billing, gateway
  bodies) is only logged (`TestClaudeErrorFixedMessages`). `LogAuth` logs only
  the base URL's scheme and host.
- Shutdown signals (`shutdownSignals`): SIGINT, SIGTERM, SIGHUP and SIGQUIT,
  so none of them skips killing round groups and removing the run root.
- Errors: `writeError` is the one error path for streamed and non-streamed
  requests. A streamed round that fails before any keepalive was sent gets its
  real status (429/503 + Retry-After), not a 200 with an SSE error event
  (`TestStreamingErrorStatus`). The streaming goroutine recovers panics:
  net/http's recovery covers only the handler goroutine, so a panic there
  would kill the whole bridge.
- `textutil.Truncate` cuts on a rune boundary, because json/v2 refuses to
  marshal invalid UTF-8 (`TestTruncateRuneBoundary`). Keep any new
  truncation rune-safe.
- `Config.CheckLimits`: `-concurrency` ≥ 1 and `-timeout` ≥ 1 s.
- The stub's `additionalProperties` default is deliberately strict (unknown
  field → `ArtexArgError`), unlike JSON Schema. It catches guessed argument
  names (the article's trap 2). Don't "fix" it to the JSON Schema default.
- Streaming is emulated: SSE keepalives while the CLI runs, then the whole answer as chunks.
