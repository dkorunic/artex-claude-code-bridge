// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package claudecli

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestChildEnv(t *testing.T) {
	parent := []string{
		"PATH=/bin", "HOME=/h", "LC_ALL=C", "XDG_CONFIG_HOME=/h/.config", "HTTPS_PROXY=http://p:3128",
		"BRIDGE_API_KEY=s", "CLAUDE_CODE_MESSAGING_TOKEN=t", "CLAUDE_ENV_FILE=/x", "CLAUDECODE=1",
		"ANTHROPIC_API_KEY=k", "GITHUB_TOKEN=g", "AWS_SECRET_ACCESS_KEY=a", "AWS_REGION=eu", "DISABLE_AUTO_COMPACT=0",
		"LC_MY_SECRET=s3", "XDG_SESSION_COOKIE=c0",
	}
	has := func(env []string, kv string) bool { return slices.Contains(env, kv) }

	env := ChildEnv(parent, false, nil)
	for _, kv := range []string{
		"PATH=/bin", "HOME=/h", "LC_ALL=C", "XDG_CONFIG_HOME=/h/.config", "HTTPS_PROXY=http://p:3128",
		"ANTHROPIC_API_KEY=k", "DISABLE_AUTO_COMPACT=1",
	} {
		if !has(env, kv) {
			t.Errorf("%s missing", kv)
		}
	}
	for _, kv := range []string{
		"BRIDGE_API_KEY=s", "CLAUDE_CODE_MESSAGING_TOKEN=t", "CLAUDE_ENV_FILE=/x", "CLAUDECODE=1",
		"GITHUB_TOKEN=g", "AWS_SECRET_ACCESS_KEY=a", "AWS_REGION=eu", "DISABLE_AUTO_COMPACT=0",
		"LC_MY_SECRET=s3", "XDG_SESSION_COOKIE=c0", // exact names only, no LC_*/XDG_* prefixes
	} {
		if has(env, kv) {
			t.Errorf("%s leaked to child (not allowlisted)", kv)
		}
	}
	if has(ChildEnv(parent, true, nil), "ANTHROPIC_API_KEY=k") {
		t.Error("ANTHROPIC_API_KEY kept despite -api-key-file")
	}
	// -pass-env opts variables in, but never the bridge key or parent-session handles.
	env = ChildEnv(parent, false, []string{"AWS_REGION", "BRIDGE_API_KEY", "CLAUDE_CODE_MESSAGING_TOKEN"})
	if !has(env, "AWS_REGION=eu") || has(env, "BRIDGE_API_KEY=s") || has(env, "CLAUDE_CODE_MESSAGING_TOKEN=t") {
		t.Errorf("-pass-env handling wrong: %v", env)
	}
}

// Characterization: the exact CLI flags (the security lockdown) must not change.
// Regenerate deliberately with: UPDATE_GOLDEN=1 go test ./...
func TestCLIArgsGolden(t *testing.T) {
	o := Options{Effort: "high", Python: "python3", KeyFile: "/home/u/.config/k"}
	code, err := o.Args("opus", true)
	if err != nil {
		t.Fatal(err)
	}
	o.KeyFile = ""
	plain, err := o.Args("haiku", false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(map[string][]string{"code_mode_sandbox_keyfile": code, "plain": plain}, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "cliargs.golden.json")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(golden, append(got, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if string(append(got, '\n')) != string(want) {
		t.Fatalf("CLI args changed:\n%s\nwant:\n%s", got, want)
	}
}

// The apiKeyHelper path goes through a shell: no path may break out of quoting.
func TestShellQuote(t *testing.T) {
	for _, s := range []string{"/home/u/key", "/tmp/it's", "a'; touch /tmp/pwned; '", "$(id) `id` \"x\" \\ \n", ""} {
		out, err := exec.Command("/bin/sh", "-c", "printf %s "+shellQuote(s)).Output()
		if err != nil || string(out) != s {
			t.Errorf("shellQuote(%q): shell saw %q (err %v)", s, out, err)
		}
	}
}

// Extra read rules reach the sandbox settings; with none, output is unchanged (golden).
func TestArgsReadRules(t *testing.T) {
	args, err := Options{Python: "python3", DenyRead: []string{"/r", "/dbg"}, AllowRead: []string{"/r/round-1"}}.Args("opus", true)
	if err != nil {
		t.Fatal(err)
	}
	settings := args[slices.Index(args, "--settings")+1]
	if !strings.Contains(settings, `"denyRead":["~/","/r","/dbg"]`) || !strings.Contains(settings, `"allowRead":["/r/round-1"]`) {
		t.Fatalf("read rules missing: %s", settings)
	}
}
