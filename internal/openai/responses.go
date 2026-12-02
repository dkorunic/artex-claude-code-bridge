// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package openai

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/dkorunic/artex-claude-code-bridge/internal/textutil"
)

// ErrResponsesInput is a Responses request the bridge can't convert.
var ErrResponsesInput = errors.New("invalid responses request")

const typeFunction = "function"

// ResponsesTool is a tool in a Responses request: function fields are flat.
type ResponsesTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  jsontext.Value `json:"parameters"`
}

// ResponsesItem is one input item: a message (Type "" or "message"), a
// function_call or a function_call_output.
type ResponsesItem struct {
	Type      string         `json:"type"`
	Role      string         `json:"role"`
	CallID    string         `json:"call_id"`
	Name      string         `json:"name"`
	Arguments string         `json:"arguments"`
	Content   jsontext.Value `json:"content"`
	Output    jsontext.Value `json:"output"`
}

// ResponsesRequest is the body of POST /v1/responses. Sampling parameters,
// store, reasoning and metadata are accepted and ignored.
type ResponsesRequest struct {
	ParallelToolCalls *bool `json:"parallel_tool_calls"`
	Text              *struct {
		Format *struct {
			Type   string         `json:"type"`
			Name   string         `json:"name"`
			Schema jsontext.Value `json:"schema"`
		} `json:"format"`
	} `json:"text"`
	Model              string          `json:"model"`
	Instructions       string          `json:"instructions"`
	PreviousResponseID string          `json:"previous_response_id"`
	Input              jsontext.Value  `json:"input"`
	Conversation       jsontext.Value  `json:"conversation"`
	ToolChoice         jsontext.Value  `json:"tool_choice"`
	Tools              []ResponsesTool `json:"tools"`
	Stream             bool            `json:"stream"`
}

// ToChat converts the request to the equivalent chat request, so both APIs
// share one validated round. Consecutive function_call items join the
// preceding assistant message, as chat's tool_calls do. The bridge keeps no
// state, so previous_response_id and conversation are refused.
func (r *ResponsesRequest) ToChat() (*ChatRequest, error) {
	if r.PreviousResponseID != "" || !isNull(r.Conversation) {
		return nil, fmt.Errorf("%w: previous_response_id and conversation are not supported (the bridge is stateless): send the whole conversation as input", ErrResponsesInput)
	}
	c := &ChatRequest{Model: r.Model, Stream: r.Stream, ParallelToolCalls: r.ParallelToolCalls}
	if r.Instructions != "" {
		s, _ := json.Marshal(r.Instructions) // decoded leniently: valid UTF-8
		c.Messages = append(c.Messages, Message{Role: "system", Content: s})
	}
	var items []ResponsesItem
	switch {
	case isNull(r.Input):
		return nil, fmt.Errorf("%w: input is required", ErrResponsesInput)
	case r.Input.Kind() == '"':
		c.Messages = append(c.Messages, Message{Role: RoleUser, Content: r.Input})
	default:
		if err := json.Unmarshal(r.Input, &items, Lenient); err != nil {
			return nil, fmt.Errorf("%w: input must be a string or an array of items: %w", ErrResponsesInput, err)
		}
	}
	for _, it := range items {
		switch it.Type {
		case "", "message":
			if it.Role == "" {
				return nil, fmt.Errorf("%w: every input message needs a role", ErrResponsesInput)
			}
			c.Messages = append(c.Messages, Message{Role: it.Role, Content: it.Content})
		case "function_call":
			tc := ToolCall{ID: it.CallID, Type: typeFunction}
			tc.Function.Name, tc.Function.Arguments = it.Name, it.Arguments
			if n := len(c.Messages); n > 0 && c.Messages[n-1].Role == RoleAssistant {
				c.Messages[n-1].ToolCalls = append(c.Messages[n-1].ToolCalls, tc)
			} else {
				c.Messages = append(c.Messages, Message{Role: RoleAssistant, ToolCalls: []ToolCall{tc}})
			}
		case "function_call_output":
			c.Messages = append(c.Messages, Message{Role: "tool", ToolCallID: it.CallID, Content: it.Output})
		case "reasoning": // another model's reasoning: nothing to render
		default:
			return nil, fmt.Errorf("%w: unsupported input item type %q", ErrResponsesInput, textutil.Truncate(it.Type, 64))
		}
	}
	for _, t := range r.Tools {
		var ct Tool
		ct.Type = t.Type
		ct.Function.Name, ct.Function.Description, ct.Function.Parameters = t.Name, t.Description, t.Parameters
		c.Tools = append(c.Tools, ct)
	}
	// A named function is {"type":"function","name":…} here, nested in chat.
	c.ToolChoice = r.ToolChoice
	var named struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(r.ToolChoice, &named, Lenient) == nil && named.Type == typeFunction && named.Name != "" {
		c.ToolChoice, _ = json.Marshal(map[string]any{"type": typeFunction, typeFunction: map[string]string{"name": named.Name}})
	}
	if r.Text != nil && r.Text.Format != nil {
		c.ResponseFormat = &ResponseFormat{Type: r.Text.Format.Type}
		c.ResponseFormat.JSONSchema.Name, c.ResponseFormat.JSONSchema.Schema = r.Text.Format.Name, r.Text.Format.Schema
	}

	return c, nil
}

func isNull(v jsontext.Value) bool { return len(v) == 0 || string(v) == "null" }
