// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package claudecli

import (
	"slices"
	"strings"
)

// parentSessionVars are set by a parent Claude Code session (e.g. when the
// bridge is started from one). They describe that session, not ours, and
// include a socket and token for messaging it, which the agent must never get.
var parentSessionVars = []string{
	"CLAUDECODE", "CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_SESSION_ATTENDED",
	"CLAUDE_PID", "CLAUDE_EFFORT", "TRACEPARENT", "CLAUDE_CODE_INVOKED_SKILLS", "CLAUDE_ENV_FILE",
	"CLAUDE_CODE_ENTRYPOINT", "CLAUDE_AGENT_SDK_VERSION", "CLAUDE_CODE_EXECPATH",
	"CLAUDE_CODE_SSE_PORT", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN",
}

// childEnvFixed is set on every Claude Code child, overriding the parent.
var childEnvFixed = []string{
	"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", // no update checks/telemetry on each per-round start
	"DISABLE_AUTO_COMPACT=1",                     // ARTEX owns the history; never summarize it mid-round
	"CLAUDE_CODE_SILENT_TURN_REMINDER=0",         // no injected "user hasn't heard from you" text
	"ENABLE_CLAUDEAI_MCP_SERVERS=0",              // no claude.ai connectors (Gmail, Drive, ...)
}

// childEnvAllow is everything a child gets from the bridge's environment by
// default: what the CLI and python3 need to run, reach Anthropic through a
// proxy, and find their config. Anything else (cloud keys, tokens, other
// secrets in the operator's shell) is withheld, because the CLI passes its
// environment on to the agent's scripts. Add more with -pass-env.
var childEnvAllow = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LANGUAGE", "TERM", "TMPDIR", "TZ",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
	"LC_ALL", "LC_CTYPE", "LC_COLLATE", "LC_MESSAGES", "LC_NUMERIC", "LC_TIME", "LC_MONETARY",
	"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	"CLAUDE_CONFIG_DIR", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL",
	"ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
}

// ChildEnv builds a Claude Code child's environment from an allowlist:
// childEnvAllow, plus the Anthropic credential variables unless an API key
// file is used (keyFile), plus the operator's explicit pass names
// (-pass-env), then childEnvFixed. BRIDGE_API_KEY and a parent Claude Code
// session's variables never pass, even if listed.
func ChildEnv(parent []string, keyFile bool, pass []string) []string {
	env := slices.DeleteFunc(slices.Clone(parent), func(e string) bool {
		name, _, _ := strings.Cut(e, "=")
		// Exact names only: prefixes like LC_* or XDG_* also match secrets
		// (sshd's default AcceptEnv LC_* is a common way to ship them).
		allowed := slices.Contains(childEnvAllow, name) || slices.Contains(pass, name) ||
			(!keyFile && slices.Contains(CredVars, name))
		never := name == "BRIDGE_API_KEY" || slices.Contains(parentSessionVars, name) ||
			slices.ContainsFunc(childEnvFixed, func(f string) bool { return strings.HasPrefix(f, name+"=") })

		return !allowed || never
	})

	return append(env, childEnvFixed...)
}

// CredVars are the environment variables Claude Code authenticates with.
var CredVars = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}
