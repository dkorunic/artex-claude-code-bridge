// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

// Package openai holds the OpenAI chat-completions wire types the bridge speaks.
package openai

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
)

// Lenient accepts invalid UTF-8 and lone surrogates in JSON strings (they
// become U+FFFD), as encoding/json v1 did. Request content carries raw target
// output relayed by the client, which may contain them; v2 rejects them by
// default, which would fail the whole request.
var Lenient = jsontext.AllowInvalidUTF8(true)

// Message roles.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// ToolCall is one function call in an assistant message or stream delta.
type ToolCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Message is one chat message; Content may be a string or a parts array.
type Message struct {
	Role       string         `json:"role"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Content    jsontext.Value `json:"content"`
	ToolCalls  []ToolCall     `json:"tool_calls,omitempty"`
}

// Tool is a function the client offers, with its JSON Schema parameters.
type Tool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  jsontext.Value `json:"parameters"`
	} `json:"function"`
}

// ResponseFormat is the request's response_format: "text", "json_object" or
// "json_schema" (with JSONSchema.Schema).
type ResponseFormat struct {
	Type       string `json:"type"`
	JSONSchema struct {
		Name   string         `json:"name"`
		Schema jsontext.Value `json:"schema"`
	} `json:"json_schema"`
}

// ChatRequest is the body of POST /v1/chat/completions. Sampling parameters
// (temperature, max_tokens, stop, seed…) are accepted and ignored: the CLI
// has no way to set them.
type ChatRequest struct {
	ParallelToolCalls *bool           `json:"parallel_tool_calls"`
	N                 *int            `json:"n"`
	ResponseFormat    *ResponseFormat `json:"response_format"`
	StreamOptions     *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Tools    []Tool    `json:"tools"`
	// ToolChoice: see ToolChoiceMode.
	ToolChoice jsontext.Value `json:"tool_choice"`
	Stream     bool           `json:"stream"`
}

// ToolChoiceMode decodes tool_choice into a mode and a function name. The
// mode is "auto" (also when absent or unrecognised), "none" or "required"; a
// named function ({"type":"function","function":{"name":…}}) gives
// "required" and its name.
func (r *ChatRequest) ToolChoiceMode() (string, string) {
	var s string
	if json.Unmarshal(r.ToolChoice, &s, Lenient) == nil {
		if s == "none" || s == "required" {
			return s, ""
		}

		return "auto", ""
	}
	var named struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(r.ToolChoice, &named, Lenient) == nil && named.Function.Name != "" {
		return "required", named.Function.Name
	}

	return "auto", ""
}

// WantsJSON reports whether response_format asks for a JSON object.
func (r *ChatRequest) WantsJSON() bool {
	return r.ResponseFormat != nil && (r.ResponseFormat.Type == "json_object" || r.ResponseFormat.Type == "json_schema")
}

// Usage reports token counts, including prompt-cache reads.
type Usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// ContentText flattens a message's content (string or parts) to text,
// noting non-text parts as "[type omitted]".
func ContentText(raw jsontext.Value) string {
	var s string
	if json.Unmarshal(raw, &s, Lenient) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts, Lenient) == nil {
		var out []string
		for _, p := range parts {
			if p.Text != "" {
				out = append(out, p.Text)
			} else if p.Type != "" && p.Type != "text" {
				out = append(out, "["+p.Type+" omitted]")
			}
		}

		return strings.Join(out, "\n")
	}
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	// Other JSON (an object, a number…): decode and re-encode, so escapes such
	// as \u003c\u003c become the characters they spell and can be defused.
	var v any
	if json.Unmarshal(raw, &v, Lenient) == nil {
		if b, err := json.Marshal(v, json.Deterministic(true)); err == nil {
			return string(b)
		}
	}

	return string(raw)
}
