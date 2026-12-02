// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package openai

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
)

func TestToolChoiceMode(t *testing.T) {
	for _, tc := range []struct {
		raw, mode, name string
	}{
		{``, "auto", ""},
		{`null`, "auto", ""},
		{`"auto"`, "auto", ""},
		{`"none"`, "none", ""},
		{`"required"`, "required", ""},
		{`"bogus"`, "auto", ""},
		{`{"type":"function","function":{"name":"Bash"}}`, "required", "Bash"},
		{`{"type":"function","function":{}}`, "auto", ""},
		{`{"type":"allowed_tools","allowed_tools":{"mode":"auto"}}`, "auto", ""},
		{`42`, "auto", ""},
	} {
		r := ChatRequest{ToolChoice: jsontext.Value(tc.raw)}
		if mode, name := r.ToolChoiceMode(); mode != tc.mode || name != tc.name {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.raw, mode, name, tc.mode, tc.name)
		}
	}
}

func TestWantsJSON(t *testing.T) {
	for typ, want := range map[string]bool{"text": false, "json_object": true, "json_schema": true, "": false} {
		r := ChatRequest{ResponseFormat: &ResponseFormat{Type: typ}}
		if r.WantsJSON() != want {
			t.Errorf("%q: got %v", typ, !want)
		}
	}
	if (&ChatRequest{}).WantsJSON() {
		t.Error("absent response_format wants JSON")
	}
}

func TestContentText(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
	}{
		{`"plain"`, "plain"},
		{``, ""},
		{`null`, ""},
		{`[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"x"}},{"type":"text","text":"b"}]`, "a\n[image_url omitted]\nb"},
		{`[{"type":"text","text":""}]`, ""},
		{`[]`, ""},
		// Escapes in non-text JSON are decoded, so they can be defused later.
		{`{"k":"<<END"}`, `{"k":"<<END"}`},
		{`7`, "7"},
		{`["a","b"]`, `["a","b"]`},
		// Invalid JSON is passed through as is.
		{`{broken`, `{broken`},
	} {
		if got := ContentText(jsontext.Value(tc.raw)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.raw, got, tc.want)
		}
	}
	// Invalid UTF-8 and lone surrogates become U+FFFD instead of failing.
	if got := ContentText(jsontext.Value("\"a\xffb\\ud800\"")); got != "a�b�" {
		t.Errorf("lenient decode: got %q", got)
	}
}

// The request decodes the fields the bridge acts on; unknown fields are ignored.
func TestChatRequestDecode(t *testing.T) {
	body := `{"model":"m","n":1,"parallel_tool_calls":false,"temperature":0.2,"stream":true,
	"stream_options":{"include_usage":true},
	"response_format":{"type":"json_schema","json_schema":{"name":"s","schema":{"type":"object"}}},
	"tools":[{"type":"function","function":{"name":"f","description":"d","parameters":{"type":"object"}}}],
	"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
	{"role":"tool","tool_call_id":"c1","content":"ok"}]}`
	var r ChatRequest
	if err := json.Unmarshal([]byte(body), &r, Lenient); err != nil {
		t.Fatal(err)
	}
	if r.Model != "m" || *r.N != 1 || *r.ParallelToolCalls || !r.Stream || !r.StreamOptions.IncludeUsage ||
		r.ResponseFormat.JSONSchema.Name != "s" || !strings.Contains(string(r.ResponseFormat.JSONSchema.Schema), "object") ||
		len(r.Tools) != 1 || r.Tools[0].Type != "function" || r.Tools[0].Function.Description != "d" ||
		r.Messages[0].ToolCalls[0].ID != "c1" || r.Messages[1].ToolCallID != "c1" {
		t.Fatalf("decoded %+v", r)
	}
}

// A Responses request becomes the equivalent chat request: instructions as a
// system message, function_call items folded into the assistant turn, flat
// tools and tool_choice nested, text.format as response_format.
func TestResponsesToChat(t *testing.T) {
	body := `{"model":"m","stream":true,"instructions":"be brief","parallel_tool_calls":false,
	"tools":[{"type":"function","name":"f","description":"d","parameters":{"type":"object"}}],
	"tool_choice":{"type":"function","name":"f"},
	"text":{"format":{"type":"json_schema","name":"s","schema":{"type":"object"}}},
	"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},
	{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]},
	{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},
	{"type":"function_call","call_id":"c2","name":"f","arguments":"{\"a\":1}"},
	{"type":"reasoning","summary":[]},
	{"type":"function_call_output","call_id":"c1","output":"done"}]}`
	var rr ResponsesRequest
	if err := json.Unmarshal([]byte(body), &rr, Lenient); err != nil {
		t.Fatal(err)
	}
	c, err := rr.ToChat()
	if err != nil {
		t.Fatal(err)
	}
	m := c.Messages
	if len(m) != 4 || m[0].Role != "system" || ContentText(m[0].Content) != "be brief" ||
		ContentText(m[1].Content) != "hi" || m[2].Role != RoleAssistant || len(m[2].ToolCalls) != 2 ||
		m[2].ToolCalls[1].Function.Arguments != `{"a":1}` || m[3].Role != "tool" || m[3].ToolCallID != "c1" ||
		ContentText(m[3].Content) != "done" {
		t.Fatalf("messages %+v", m)
	}
	if mode, name := c.ToolChoiceMode(); mode != "required" || name != "f" {
		t.Errorf("tool_choice: %s %s", mode, name)
	}
	if !c.Stream || c.Model != "m" || *c.ParallelToolCalls || !c.WantsJSON() || c.ResponseFormat.JSONSchema.Name != "s" ||
		len(c.Tools) != 1 || c.Tools[0].Function.Name != "f" || c.Tools[0].Function.Description != "d" {
		t.Fatalf("decoded %+v", c)
	}

	// A string input is one user message.
	rr = ResponsesRequest{Input: jsontext.Value(`"hello"`)}
	if c, err := rr.ToChat(); err != nil || len(c.Messages) != 1 || ContentText(c.Messages[0].Content) != "hello" {
		t.Fatalf("string input: %+v %v", c, err)
	}
	for _, bad := range []ResponsesRequest{
		{},
		{Input: jsontext.Value(`"x"`), PreviousResponseID: "resp_1"},
		{Input: jsontext.Value(`"x"`), Conversation: jsontext.Value(`"conv_1"`)},
		{Input: jsontext.Value(`[{"type":"web_search_call"}]`)},
		{Input: jsontext.Value(`[{"content":"no role"}]`)},
		{Input: jsontext.Value(`42`)},
	} {
		if _, err := bad.ToChat(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
