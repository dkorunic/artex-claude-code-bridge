# artex-claude-code-bridge

An OpenAI-compatible endpoint (`/v1/chat/completions`, `/v1/responses`, `/v1/models`) backed by
the Claude Code CLI. It lets [ARTEX](https://getfailsafe.com/failsafe-artex-safe-fork-security-audit)
use Claude Code as its LLM.

This is an unofficial community project, not affiliated with or endorsed by
Anthropic or ARTEX. Use it only against systems you own or are authorized in
writing to test.

## How it works

Each request runs one `claude -p` round in a fresh, sandboxed work directory.

```mermaid
sequenceDiagram
    autonumber
    participant A as ARTEX
    participant B as Bridge
    participant C as claude -p
    participant P as python3 round.py (sandboxed)
    participant T as Target
    A->>B: POST /v1/chat/completions (messages, tools)
    B->>B: client IP, browser and auth checks, limits
    B->>B: fresh work dir with artex_tools.py and tools.json
    B->>C: prompt on stdin (stream-json)
    C->>P: write round.py and run it
    P->>P: stubs validate arguments, append to calls.jsonl
    P-->>C: done, or ArtexArgError (fix and rerun)
    C-->>B: result line (text, usage)
    B->>B: read calls.jsonl, drop duplicates, redact nonce, remove work dir
    B-->>A: tool_calls (finish_reason tool_calls)
    Note over B,P: the bridge side never executes a tool or reaches a target
    A->>T: execute behind scope gate, approvals, recording proxy
    T-->>A: output
    A->>B: next request with the tool results (framed as UNTRUSTED)
```

- **With `tools` in the request: code mode.**
  - The bridge writes `artex_tools.py`, one stub function per tool.
  - Claude writes `round.py`, which calls the stubs, and runs it with
    `python3 round.py`.
  - The stubs validate each call against the tool's JSON Schema and **record**
    it in `calls.jsonl`. Nothing is executed.
  - The bridge returns the recorded calls as OpenAI `tool_calls`. ARTEX
    executes them behind its own scope gate, approvals and recording proxy,
    and sends the results in the next request.
- **Without `tools` (or with `tool_choice: "none"`):** a plain text answer.
- **Streaming (`stream: true`)** is supported: SSE keepalives while the round
  runs, then the answer as chunks. With `stream_options.include_usage`, usage
  arrives in a final chunk with empty `choices`; otherwise it rides on the
  finish chunk.
- **Request fields honoured:** `tool_choice` (`auto`, `none`, `required`, or a
  named function, which offers only that tool), `parallel_tool_calls: false`
  (at most one call is returned), and `response_format` (`json_object` /
  `json_schema`: the model is told to answer with JSON only, and a wrapping
  code fence is stripped). `required` and the JSON schema are instructions to
  the model, not guarantees.
- **Not supported:** `n` > 1 (400), non-`function` tool types (400), legacy
  `functions`/`function_call`. Sampling fields (`temperature`, `top_p`,
  `max_tokens`, `stop`, `seed`, `logprobs`…) are accepted and ignored: the
  CLI can't set them.
- Errors use OpenAI's shape (`error.message`, `error.type` such as
  `invalid_request_error` or `rate_limit_error`). `GET /v1/models/claude-code`
  works; unknown routes get a JSON 404.
- **Prompt caching:** each round's prompt extends the previous one, so
  Anthropic's prompt cache reuses the conversation (see `cached_tokens` in
  `usage`).

## Requirements

- macOS or Linux. The Claude Code OS sandbox (Seatbelt or bubblewrap) is
  required.
- The Claude Code CLI installed and signed in, or an Anthropic API key file.
- `python3`, outside `$HOME`.
- Go 1.27 to build.

## Quick start

```sh
go build -o artex-claude-code-bridge .           # or: task build

export BRIDGE_API_KEY=$(openssl rand -hex 32)    # required, min. 16 chars
./artex-claude-code-bridge                       # 127.0.0.1:9898, sonnet, effort high
```

```sh
curl -s http://127.0.0.1:9898/v1/chat/completions \
  -H "Authorization: Bearer $BRIDGE_API_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"claude-code",
       "messages":[{"role":"user","content":"Queue a DNS lookup of www.example.com"}],
       "tools":[{"type":"function","function":{"name":"Bash",
         "parameters":{"type":"object","required":["command"],
                       "properties":{"command":{"type":"string"}}}}}]}'
# → finish_reason "tool_calls", e.g. tool_calls: Bash({"command":"dig www.example.com"})
```

### ARTEX LLM profile

| Field    | Value                                   |
|----------|-----------------------------------------|
| Format   | `openai`                                |
| Base URL | `http://host.docker.internal:9898/v1`   |
| Model    | `claude-code` (or any Claude model name) |
| API key  | the value of `BRIDGE_API_KEY`           |

- **Docker Desktop:** containers reach the bridge through
  `host.docker.internal`, arriving as loopback.
- **Linux:** add `extra_hosts: ["host.docker.internal:host-gateway"]` to the
  ARTEX service. The bridge also listens on the Docker/Podman bridge IPs by
  default.
- **A custom hostname** for the bridge needs `-allow-host <name>`.
- **Restarts:** pause ARTEX tasks before restarting the bridge.

The same profile in ARTEX's `.env.safe`. Complete production examples:
[`examples/.env.safe`](examples/.env.safe) and
[`examples/docker-compose.safe.yml`](examples/docker-compose.safe.yml)
(ARTEX's compose file plus `extra_hosts` for Linux).

```sh
ARTEX_LLM_PROVIDER=openai          # explicit: a stray ANTHROPIC_API_KEY would otherwise win
OPENAI_API_KEY=<BRIDGE_API_KEY>    # sent as the bearer token; mismatch → 401
ARTEX_LLM_MODEL=claude-code
ARTEX_LLM_BASE_URL=http://host.docker.internal:9898/v1
ARTEX_LLM_PROXY=                   # empty: requests must reach the bridge directly
ARTEX_LLM_STREAM=1                 # keepalives during long rounds avoid client timeouts
```

- **Linux startup order:** the compose stack gets its own `br-…` network, and
  the bridge picks its Docker listen addresses at startup. Run
  `docker compose up` first, then start or restart the bridge.
- **1M context:** with `-model 'sonnet[1m]'`, also raise ARTEX's context window
  setting to 1000K, or it compacts at its 200K default.

#### OpenAI Responses (`openai-responses`)

The bridge also serves `/v1/responses`. A Responses request runs the same
round as a chat completion: Claude Code gets the same prompt, with the same
sandbox and limits. So either provider works; use this one if your ARTEX
setup prefers it. Only the provider line changes:

```sh
ARTEX_LLM_PROVIDER=openai-responses
OPENAI_API_KEY=<BRIDGE_API_KEY>
ARTEX_LLM_MODEL=claude-code
ARTEX_LLM_BASE_URL=http://host.docker.internal:9898/v1   # the client appends /responses
ARTEX_LLM_PROXY=
ARTEX_LLM_STREAM=1
```

In an ARTEX LLM profile, set **Format** to `openai-responses` and keep the
other fields from the table above.

- **Stateless:** the bridge stores no responses. Each request must carry the
  whole conversation as `input` (instructions, messages, `function_call` and
  `function_call_output` items). A request with `previous_response_id` or
  `conversation` gets a 400 (`previous_response_id and conversation are not
  supported`). If ARTEX shows that error, switch back to
  `ARTEX_LLM_PROVIDER=openai`.
- **Not supported:** built-in tools (`web_search`, `file_search`, …) get a
  400. Only `function` tools are offered to Claude Code, and ARTEX executes them.
  `GET /v1/responses/{id}` returns 404.
- **Check it by hand** before pointing ARTEX at it:

  ```sh
  curl -s http://127.0.0.1:9898/v1/responses \
    -H "Authorization: Bearer $BRIDGE_API_KEY" -H 'Content-Type: application/json' \
    -d '{"model":"claude-code","input":"Reply with exactly: pong"}'
  ```

  The reply is an `"object":"response"` whose `output` holds a `message`
  item with an `output_text` part.

### Linux host troubleshooting

- **`dial tcp 172.17.0.1:9898: i/o timeout` from ARTEX:** a host firewall
  drops container-to-host traffic. Docker opens only FORWARD, not INPUT, and
  ufw defaults INPUT to DROP. Allow the compose network's bridge interface
  (`ip -br link`) to reach the port:

  ```sh
  sudo ufw allow in on br-<id> to any port 9898 proto tcp
  ```

  The `br-<id>` name changes when the network is recreated. To keep the rule
  valid, pin it in the compose file
  (`networks: {default: {driver_opts: {com.docker.network.bridge.name: artex0}}}`)
  and allow `artex0` instead. Check from the container with
  `curl -s -o /dev/null -w '%{http_code}' http://host.docker.internal:9898/v1/models`.
  `401` means the request reached the bridge.
- **Every sandboxed command fails with `apply-seccomp: write /proc/self/setgroups
  (nested userns is capability-restricted …): Permission denied`:** an Ubuntu
  host (also the hypervisor of an LXD/LXC container) applies its AppArmor
  profile `bwrap-userns-restrict` to `/usr/bin/bwrap`. The profile runs
  bwrap's children as `unpriv_bwrap`, which denies `CAP_SYS_ADMIN` in nested
  user namespaces, so Claude Code's seccomp helper can't start. The host's
  kernel log shows `apparmor="DENIED" … profile="unpriv_bwrap" … capname="sys_admin"`.
  The bridge never falls back to unsandboxed commands, so the round fails.
  - **If `kernel.apparmor_restrict_unprivileged_userns` is `0`**, any process
    can already create user namespaces, so the profile adds nothing. The
    profile matches by path, so a copy of bwrap earlier in `PATH` avoids it:

    ```sh
    sudo install -m 0755 /usr/bin/bwrap /usr/local/bin/bwrap   # redo after bubblewrap upgrades
    ```

    Verified in an LXC on an Ubuntu host: the sandbox starts and still blocks
    network access and reads of `$HOME`.
  - **If it is `1`**, unprofiled programs get restricted user namespaces, so
    the copy isn't expected to help (untested). Give the copy its own AppArmor
    profile that allows `userns` instead (see Ubuntu's `bwrap-userns-restrict`).

### Anthropic API key (recommended)

```sh
mkdir -p ~/.config/artex-bridge
install -m 600 /dev/stdin ~/.config/artex-bridge/key <<<"sk-ant-..."
./artex-claude-code-bridge -api-key-file ~/.config/artex-bridge/key
```

- **The key file must be under `$HOME`,** which the agent can't read. The CLI
  reads it through `apiKeyHelper`.
- **Without a key file** the CLI uses its subscription login, and the bridge
  warns at startup. Claude Code's
  [terms](https://code.claude.com/docs/en/legal-and-compliance) reserve that
  login for ordinary Claude Code use.
- **An Anthropic credential in the environment** (`ANTHROPIC_API_KEY` etc.)
  stops startup, because the agent could read it. Use `-api-key-file`, or
  accept the exposure with `-allow-env-credentials`.
- **Bedrock, Vertex, gateways:** pass their variables explicitly, e.g.
  `-pass-env CLAUDE_CODE_USE_BEDROCK,AWS_REGION,AWS_PROFILE`.

## Flags

| Flag | Default | Description |
|---|---|---|
| `-listen` | `127.0.0.1:9898` | comma-separated listen addresses |
| `-docker` | `true` | also listen on Docker/Podman bridge IPs and accept their subnets |
| `-allow` | | extra private client CIDRs, e.g. `192.168.65.0/24` |
| `-allow-host` | | extra `Host` names (DNS-rebinding guard) |
| `-model` | `sonnet` | model for `claude-code`; other request model names pass through (e.g. `sonnet[1m]`) |
| `-effort` | `high` | `low` … `max` |
| `-concurrency` | `4` | parallel rounds; up to 5× as many requests in flight |
| `-timeout` | `20m` | per round; also the per-process CPU-time limit of the round's processes |
| `-api-key-file` | | Anthropic API key file (under `$HOME`) |
| `-pass-env` | | extra environment variables for the CLI (visible to the agent) |
| `-allow-env-credentials` | `false` | start despite credentials in the environment or in proxy/base URLs |
| `-allow-extra-usage` | `false` | keep serving after the account switches to paid Extra Usage |
| `-debug-dir` | | per-round CLI debug logs (mode `0700`; they contain prompts) |
| `-workdir` | OS temp | parent of the work directories; must be outside `$HOME` |
| `-python` | `python3` | interpreter the agent may run; must be outside `$HOME` |
| `-claude` | `claude` | CLI binary |
| `-version` | | print the version and exit |

`BRIDGE_API_KEY` (environment variable) is the required bearer key.

## Security model

```mermaid
flowchart LR
    artex["ARTEX"]
    outside["Public addresses, browsers"]
    target["Target"]
    anthropic["Anthropic API"]

    subgraph host["Host"]
        subgraph bridge["Bridge process"]
            http["HTTP guard: client IP, Bearer key, Origin, Host, Content-Type, size limits"]
            env["Child env allowlist"]
            reader["calls.jsonl reader: regular file only, size caps, offered tools only"]
        end
        subgraph group["Per-round process group: ulimit -t, killed on timeout and shutdown"]
            cli["claude -p --restricted --strict-mcp-config, dontAsk allowlist"]
            subgraph sandbox["OS sandbox: Seatbelt or bubblewrap, fail-closed"]
                py["python3 round.py + artex_tools.py"]
                wd[("Round work dir: the only readable and writable place")]
            end
        end
        secrets[("HOME, other rounds, debug dir, CLAUDE_CONFIG_DIR, CLI temp root")]
    end
    net(("Network"))

    artex -->|"loopback or Docker bridge IP"| http
    outside -.->|"refused"| http
    http --> env --> cli
    cli -->|"only Bash(python3 round.py), Read, Write, Edit"| py
    py -->|"record calls"| wd
    wd --> reader -->|"tool_calls"| artex
    cli -->|"model requests"| anthropic
    py -.->|"blocked: denyRead"| secrets
    py -.->|"blocked: no allowed domains"| net
    artex -->|"scope gate, approvals, proxy"| target
```

| Layer | What it does |
|---|---|
| **Agent shell** | Only `python3 round.py` may run (exact allowlist, `--permission-mode dontAsk`). The Read, Write and Edit tools are confined to the work dir. No MCP servers, plugins or hooks (`--restricted`). |
| **OS sandbox** | Always on, for every round (there is no switch), and fail-closed: startup requires Seatbelt (macOS) or bubblewrap + socat (Linux); the CLI runs with `sandbox.failIfUnavailable`; and before the first round (and again after the `claude` binary changes) the bridge checks that the CLI accepted the sandbox settings, since it skips invalid ones silently. If any check fails, the bridge doesn't start or answers 503. The agent's processes get no network access. They can't read `$HOME`, other rounds (from any bridge), `-debug-dir`, `CLAUDE_CONFIG_DIR` or the CLI's temp root (other Claude Code sessions), and can't write outside their work dir. |
| **Environment** | Allowlist of exact names only (`PATH`, `HOME`, locale, XDG dirs, proxies, Anthropic routing), plus `-pass-env`. `BRIDGE_API_KEY` and parent Claude Code session variables never pass. Startup refuses Anthropic credentials, or a proxy/base URL containing `@` or not parseable, unless `-allow-env-credentials`. |
| **Processes** | Each round's processes form their own process group, killed on timeout, cancel and shutdown. Every process also gets a CPU-time limit (`ulimit -t`), including one that escapes the group with `setsid`. Cleanup removes a round's files even if the agent `chmod 0`'d or `chflags uchg`'d them. |
| **Recorded calls** | Only offered tools pass. Arguments must be JSON objects (integers stay exact). Symlinks and FIFOs are refused; the file is capped at 4 MiB and 1,000 calls. |
| **Prompt** | Tool output is framed as untrusted data, and real headings carry a per-conversation nonce. Data can't forge markers or headings: `<<` and look-alikes, invisible and combining characters, and the nonce in look-alike spellings are neutralised. The nonce is also redacted from responses, so a hijacked model can't hand it to a target. |
| **HTTP** | Clients: loopback, Docker subnets and `-allow` only; public addresses are always refused. Bearer key required. Browser requests are refused (`Origin`, non-JSON content type, unknown `Host`). At most 256 connections and 64 KiB of headers. Upstream errors are reported as fixed messages, with details in the log. |

**Not contained:**
- **CPU across a process tree.** The CPU limit applies per process, so a
  process that keeps forking short-lived workers isn't bounded by it.
- **Memory.**
- **How many processes a fork bomb can start.**

Contain these with OS facilities: a dedicated user, or on Linux a cgroup, e.g.
`systemd-run --user --scope -p CPUQuota=200% -p MemoryMax=4G -p TasksMax=256
./artex-claude-code-bridge`.

### Limits

| Limit | Value | Over the limit |
|---|---|---|
| Request body | 8 MiB, within 60 s | 400 |
| JSON shape | 200,000 values, 10,000 per array | 400 |
| Tools per request | 512 | 400 |
| Rendered prompt | 12 MiB | 400 |
| Model name | 128 bytes | 400 |
| Requests in flight | 5 × `-concurrency` | 429 + `Retry-After` |
| Response writes | 30 s each | connection closed |

**Errors:**
- Rate or usage limits: **429**. Overload: **503**. Both with `Retry-After`.
- An unknown model: **400**.
- Anything else: **502**, with details only in the bridge log.

**Extra Usage guard:** once a round is billed to paid Extra Usage, new rounds
get 429 until the usage window resets, unless `-allow-extra-usage` is set.

## Operation

```
round done in 3.8s (queue 0s, api 2.9s, overhead 900ms): model=haiku tools=1 calls=1 in=30911 (cache read 25738, write 5167) out=437
plan usage: five_hour=46% seven_day=7%
```

- **`queue`:** time spent waiting for a `-concurrency` slot. If it's often
  above zero, raise `-concurrency`.
- **First SIGINT/SIGTERM:** stops accepting requests and drains rounds, for up
  to `-timeout`.
- **A second signal, or the end of the drain:** kills the rounds still running.
- **Long engagements** may need a 1M-context model, e.g. `-model 'sonnet[1m]'`.
  Availability depends on your plan.

## Development

```sh
task build       # format (gci, gofumpt, betteralign) and build with version info
task test        # unit tests: fake CLI + real python3
task lint        # golangci-lint
goreleaser release --snapshot --clean   # linux/darwin × amd64/arm64
```

Layout: `main.go` (flags, startup, listeners) and `internal/`:

| Package | Contents |
|---|---|
| `bridge` | HTTP server, rounds |
| `claudecli` | CLI flags, environment, run, login check |
| `codemode` | stubs, calls, prompt |
| `netguard` | client and browser guards |
| `openai` | wire types |
| `textutil` | string helpers |

See `CLAUDE.md` for invariants and the reasons behind them.

## License

MIT
