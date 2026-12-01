// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

// Package claudecli runs the Claude Code CLI for one round: its locked-down
// flags, its child environment, its stream-json I/O and the login check.
package claudecli

import (
	"encoding/json/v2"
	"fmt"
	"strings"
)

// networkDeny is defence in depth; the allowlist below already denies these.
var networkDeny = []string{
	"WebFetch", "WebSearch",
	"Bash(curl *)", "Bash(wget *)", "Bash(nc *)", "Bash(ncat *)", "Bash(socat *)", "Bash(telnet *)",
	"Bash(nslookup *)", "Bash(dig *)", "Bash(host *)", "Bash(whois *)", "Bash(ping *)",
	"Bash(nmap *)", "Bash(masscan *)", "Bash(ssh *)", "Bash(scp *)", "Bash(ftp *)", "Bash(openssl *)",
}

// Options are the CLI settings that don't vary per request.
type Options struct {
	Effort, Python, KeyFile string
	// DenyRead adds paths the agent may not read (beyond $HOME); AllowRead
	// re-opens paths inside them (the round's own work dir). Real paths only:
	// the sandbox matches resolved paths, so resolve symlinks first.
	DenyRead, AllowRead []string
}

// Args returns the CLI flags for one round: the permission allowlist, the
// network denylist and the OS sandbox settings. The sandbox is always on, in
// plain mode too, and fails closed (failIfUnavailable): the CLI refuses to
// start rather than run the agent's commands unsandboxed.
func (o Options) Args(model string, codeMode bool) ([]string, error) {
	args := []string{
		"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--no-session-persistence",
		"--model", model, "--effort", o.Effort,
		// Ignore user/project settings, plugins, hooks and MCP servers, and keep
		// the file tools inside the round's work directory.
		"--restricted", "--strict-mcp-config",
		"--permission-mode", "dontAsk", "--permission-prompts", "none",
		"--disallowedTools", strings.Join(networkDeny, ","),
	}
	settings := map[string]any{
		// OS sandbox for Bash, so it covers Python too: no network (only
		// ARTEX's tools reach targets) and no reading $HOME (credentials,
		// SSH keys, -api-key-file), which could be smuggled out via a tool call.
		"sandbox": map[string]any{
			"enabled": true, "allowUnsandboxedCommands": false,
			// Refuse to start, rather than fall back to running unsandboxed,
			// when the OS sandbox can't work (e.g. Linux without bubblewrap).
			"failIfUnavailable": true,
			// Otherwise the CLI auto-approves every sandboxed Bash command and
			// the exact-command allowlist below is never applied (verified).
			"autoAllowBashIfSandboxed": false,
			"network":                  map[string]any{"allowedDomains": []string{}},
			"filesystem":               readRules(o.DenyRead, o.AllowRead),
		},
	}
	if o.KeyFile != "" {
		// Run by the CLI itself through a shell, outside the sandbox. Quoted here
		// rather than trusting callers (bridge.Config.CheckPaths also rejects ').
		settings["apiKeyHelper"] = "cat " + shellQuote(o.KeyFile)
	}
	if !codeMode {
		args = append(args, "--tools", "")
	} else {
		args = append(args,
			"--tools", "Bash,Read,Write,Edit",
			// Exact command, no wildcard: the shell may run the round's script
			// and nothing else (no "python3 -c …", no other script, no flags).
			"--allowedTools", fmt.Sprintf("Bash(%s %s),Read,Write,Edit", o.Python, Script),
		)
	}
	b, err := json.Marshal(settings, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encode settings: %w", err)
	}
	args = append(args, "--settings", string(b))

	return args, nil
}

// Script is the only file the agent's shell may run, as "<python> Script".
const Script = "round.py"

// shellQuote single-quotes s for a POSIX shell, so no character in it can
// end the quoting or start a new command.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// readRules is the sandbox filesystem block: $HOME and deny are unreadable,
// except allow (verified live: allowRead overrides a parent denyRead).
func readRules(deny, allow []string) map[string]any {
	fs := map[string]any{"denyRead": append([]string{"~/"}, deny...)}
	if len(allow) > 0 {
		fs["allowRead"] = allow
	}

	return fs
}
