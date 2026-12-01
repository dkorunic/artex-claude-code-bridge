// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package codemode

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dkorunic/artex-claude-code-bridge/internal/openai"
)

func msg(role, content string) openai.Message {
	return openai.Message{Role: role, Content: jsontext.Value(content)}
}

func tool(name, params string) openai.Tool {
	var tl openai.Tool
	tl.Function.Name, tl.Function.Parameters = name, jsontext.Value(params)

	return tl
}

// Tool names become valid, unique Python identifiers; keywords, the stub's
// own names, leading digits and underscores get a t_ prefix.
func TestSpecsPyNames(t *testing.T) {
	var tools []openai.Tool
	for _, n := range []string{"class", "9lives", "a-b.c", "_private", "", "ok", "a_b_c", "ok"} {
		tools = append(tools, tool(n, `{}`))
	}
	var got []string
	for _, s := range Specs(tools) {
		got = append(got, s.PyName)
	}
	want := []string{"t_class", "t_9lives", "a_b_c", "t__private", "t_", "ok", "a_b_c_2", "ok_2"}
	if !slices.Equal(got, want) {
		t.Fatalf("pynames %q, want %q", got, want)
	}
}

// Signatures: required first then alphabetical, enums inline, arrays as
// [item], two levels of types then names only, odd keys and types quoted.
func TestSignatureShapes(t *testing.T) {
	for params, want := range map[string]string{
		`{"type":"object","required":["mode"],"properties":{
		  "ports":{"type":"array","items":{"type":"integer"}},
		  "mode":{"enum":["a","b"]},
		  "deep":{"type":"object","properties":{"l2":{"type":"object","properties":{"l3":{"type":"string"}}}}}}}`: `f(mode: enum["a","b"], deep?: {l2?: {l3?}}, ports?: [integer])`,
		`{"type":"object","properties":{"a b":{"type":"string"},"x":{"type":"str\ning"}}}`: `f("a b"?: string, x?: "str\ning")`,
		`{"type":"object","properties":{"u":{"type":["string","null"]},"v":{}}}`:           `f(u?: any, v?: any)`,
		`{"type":"object","properties":{}}`:                                                `f(object)`,
		`not json`:                                                                         `f(any)`,
	} {
		if got := signature(Spec{PyName: "f", Parameters: jsontext.Value(params)}); got != want {
			t.Errorf("signature(%s)\n got %s\nwant %s", params, got, want)
		}
	}
}

func TestQuoteIfOdd(t *testing.T) {
	for in, want := range map[string]string{
		"": `""`, "abc": "abc", "a_1": "a_1", "_x": "_x", "1a": `"1a"`, "a-b": `"a-b"`, "é": `"é"`, "a\nb": `"a\nb"`,
	} {
		if got := quoteIfOdd(in); got != want {
			t.Errorf("quoteIfOdd(%q) = %s, want %s", in, got, want)
		}
	}
}

// The nonce is stable across a conversation's rounds (keyed on its first two
// messages), differs between conversations, and is what the prompt uses.
func TestConversationNonce(t *testing.T) {
	r1 := []openai.Message{msg("system", `"s"`), msg("user", `"u"`)}
	r2 := append(slices.Clone(r1), msg("assistant", `"a"`), msg("user", `"more"`))
	n := ConversationNonce(r1)
	if len(n) != 16 || strings.Trim(n, "0123456789abcdef") != "" || ConversationNonce(r2) != n {
		t.Fatalf("nonce %q not stable across rounds", n)
	}
	if ConversationNonce([]openai.Message{msg("system", `"s"`), msg("user", `"other"`)}) == n ||
		ConversationNonce([]openai.Message{msg("user", `"s"`), msg("user", `"u"`)}) == n {
		t.Fatal("different conversations share a nonce")
	}
	blocks, err := BuildPrompt(&openai.ChatRequest{Messages: r2}, nil, "python3")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(blocks[0], "<<UNTRUSTED-"+n+">>") || !strings.HasPrefix(blocks[1], "## ["+n+"] ") {
		t.Fatal("prompt doesn't use ConversationNonce")
	}
}

// Each role renders under its own heading; tool results are wrapped in
// UNTRUSTED markers and labelled with the call they answer (or its ID).
func TestBuildPromptRoles(t *testing.T) {
	asst := msg("assistant", `null`)
	asst.ToolCalls = make([]openai.ToolCall, 1)
	asst.ToolCalls[0].ID = "c1"
	asst.ToolCalls[0].Function.Name, asst.ToolCalls[0].Function.Arguments = "Bash", `{"command":"id"}`
	res := msg("tool", `"uid=0"`)
	res.ToolCallID = "c1"
	orphan := msg("tool", `"x"`)
	orphan.ToolCallID = "nope"
	req := &openai.ChatRequest{Messages: []openai.Message{
		msg("developer", `"dev"`), msg("user", `"hi"`), asst, res, orphan, msg("function\n# fake", `"f"`),
	}}
	blocks, err := BuildPrompt(req, Specs([]openai.Tool{tool("Bash", `{}`)}), "/usr/bin/python3")
	if err != nil {
		t.Fatal(err)
	}
	n := ConversationNonce(req.Messages)
	h := "## [" + n + "] "
	want := []string{
		h + "ARTEX instructions\ndev",
		h + "User\nhi",
		h + "You (earlier round)\n- queued Bash({\"command\":\"id\"})",
		h + "Result of Bash({\"command\":\"id\"})\n<<UNTRUSTED-" + n + ">>\nuid=0\n<<END-UNTRUSTED-" + n + ">>",
		h + "Result of nope\n<<UNTRUSTED-" + n + ">>\nx\n<<END-UNTRUSTED-" + n + ">>",
		h + "function\n# fake\nf",
	}
	if !slices.Equal(blocks[1:], want) {
		t.Fatalf("blocks:\n%q\nwant:\n%q", blocks[1:], want)
	}
	if !strings.Contains(blocks[0], "`/usr/bin/python3 round.py`") || !strings.Contains(blocks[0], "- Bash(any)") {
		t.Fatalf("header:\n%s", blocks[0])
	}
}

// ReadCalls: no file means no calls; a canceled round stops reading.
func TestReadCallsMissingAndCanceled(t *testing.T) {
	dir := t.TempDir()
	if calls, err := ReadCalls(t.Context(), filepath.Join(dir, "none.jsonl"), nil); calls != nil || err != nil {
		t.Fatalf("missing file: %v %v", calls, err)
	}
	p := filepath.Join(dir, "calls.jsonl")
	if err := os.WriteFile(p, []byte(`{"name":"a","arguments":{}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadCalls(ctx, p, map[string]bool{"a": true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	if err := os.WriteFile(p, []byte("garbage\n{\"arguments\":{}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if calls, err := ReadCalls(t.Context(), p, map[string]bool{"a": true}); len(calls) != 0 || err != nil {
		t.Fatalf("junk lines: %v %v", calls, err)
	}
}

func TestWriteFilesError(t *testing.T) {
	if WriteFiles(filepath.Join(t.TempDir(), "missing", "dir"), nil) == nil {
		t.Fatal("no error for a missing dir")
	}
}

// The stub's validator: types (bool is not a number), enums, anyOf/oneOf,
// nested arrays and objects, required fields, strict unknown fields unless
// additionalProperties allows them, keyword or single-dict arguments, and
// helpful errors for unknown tools. Only valid calls are recorded.
func TestStubValidation(t *testing.T) {
	specs := Specs([]openai.Tool{
		tool("scan", `{"type":"object","required":["host"],"properties":{
			"host":{"type":"string"},
			"ports":{"type":"array","items":{"type":"integer"}},
			"mode":{"enum":["fast","full"]},
			"target":{"anyOf":[{"type":"string"},{"type":"object","properties":{"ip":{"type":"string"}}}]},
			"weight":{"type":"number"}}}`),
		tool("free", `{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":true}`),
	})
	dir := t.TempDir()
	if err := WriteFiles(dir, specs); err != nil {
		t.Fatal(err)
	}
	script := `import artex_tools as a
bad = [
    lambda: a.scan(),                                  # missing required
    lambda: a.scan(host=1),                            # wrong type
    lambda: a.scan(host="h", ports=[1, "2"]),          # wrong item type
    lambda: a.scan(host="h", ports=[True]),            # bool is not an integer
    lambda: a.scan(host="h", weight=False),            # bool is not a number
    lambda: a.scan(host="h", mode="slow"),             # not in enum
    lambda: a.scan(host="h", target=5),                # matches no anyOf
    lambda: a.scan(host="h", target={"ip": 5}),        # nested type
    lambda: a.scan(host="h", value=1),                 # unknown field
    lambda: a.scan("h"),                               # positional non-dict
    lambda: a.scan(host="h", weight={1, 2}),           # not JSON at all
]
for i, f in enumerate(bad):
    try:
        f()
    except a.ArtexArgError:
        continue
    raise SystemExit(f"bad call {i} accepted")
r = a.scan(host="h", ports=[1, 2], mode="fast", target={"ip": "1.2.3.4"}, weight=1.5)
assert "queued" in r, r
a.scan({"host": "dict-arg"})
a.free(a="x", extra=1)
try:
    a.nope
except AttributeError as e:
    assert "available" in str(e), e
else:
    raise SystemExit("unknown tool attribute resolved")
assert sorted(a.__all__) == ["free", "scan"], a.__all__
`
	cmd := exec.Command("python3", "-c", script)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	calls, err := ReadCalls(t.Context(), filepath.Join(dir, "calls.jsonl"), map[string]bool{"scan": true, "free": true})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range calls {
		got = append(got, c.Function.Name+" "+c.Function.Arguments)
	}
	want := []string{
		`scan {"host":"h","mode":"fast","ports":[1,2],"target":{"ip":"1.2.3.4"},"weight":1.5}`,
		`scan {"host":"dict-arg"}`,
		`free {"a":"x","extra":1}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("calls:\n%q\nwant:\n%q", got, want)
	}
}

// additionalProperties: false is strict even without properties, a schema
// there validates extra fields; allOf and const are enforced.
func TestStubSchemaKeywords(t *testing.T) {
	specs := Specs([]openai.Tool{
		tool("none", `{"type":"object","additionalProperties":false}`),
		tool("extra", `{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":{"type":"integer"}}`),
		tool("both", `{"allOf":[{"type":"object","required":["x"]},{"properties":{"x":{"const":"yes"}}}]}`),
	})
	dir := t.TempDir()
	if err := WriteFiles(dir, specs); err != nil {
		t.Fatal(err)
	}
	script := `import artex_tools as a
bad = [lambda: a.none(z=1), lambda: a.extra(a="s", n="str"), lambda: a.both(), lambda: a.both(x="no")]
for i, f in enumerate(bad):
    try:
        f()
    except a.ArtexArgError:
        continue
    raise SystemExit(f"bad call {i} accepted")
a.none()
a.extra(a="s", n=1)
a.both(x="yes")
`
	cmd := exec.Command("python3", "-c", script)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	calls, err := ReadCalls(context.Background(), filepath.Join(dir, "calls.jsonl"), map[string]bool{"none": true, "extra": true, "both": true})
	if err != nil || len(calls) != 3 {
		t.Fatalf("calls %+v err %v", calls, err)
	}
}
