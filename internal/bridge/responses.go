// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package bridge

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"time"

	"github.com/dkorunic/artex-claude-code-bridge/internal/openai"
	"github.com/dkorunic/artex-claude-code-bridge/internal/textutil"
)

// responsesFormat serves POST /v1/responses on the chat round path: the
// request is converted to a chat request, the result rendered as a response.
var responsesFormat = apiFormat{
	parse: func(body []byte) (*openai.ChatRequest, error) {
		var rr openai.ResponsesRequest
		if err := json.Unmarshal(body, &rr, openai.Lenient); err != nil {
			return nil, fmt.Errorf("invalid JSON: %w", err)
		}

		return rr.ToChat()
	},
	reply: func(w http.ResponseWriter, req *openai.ChatRequest, res result) {
		writeJSON(w, http.StatusOK, responseBody(req, "resp_"+textutil.RandHex(12), time.Now().Unix(),
			"completed", responseItems(res), &res, nil))
	},
	stream: responsesStream,
	streamError: func(s sse, req *openai.ChatRequest, code int, msg string) {
		errCode := "server_error" // error.code is an enum: no client-error member fits
		if code == http.StatusTooManyRequests {
			errCode = "rate_limit_exceeded"
		}
		s.send("response.failed", map[string]any{
			keyType: "response.failed", "sequence_number": 0,
			keyResponse: responseBody(req, "resp_"+textutil.RandHex(12), time.Now().Unix(), "failed", nil, nil,
				map[string]any{"code": errCode, keyMessage: msg}),
		})
	},
}

// responseItems are a round's output items: the assistant message (if any
// text) and one function_call per queued call.
func responseItems(res result) []map[string]any {
	var items []map[string]any
	if res.content != "" {
		items = append(items, map[string]any{
			keyType: keyMessage, "id": "msg_" + textutil.RandHex(12), keyStatus: "completed", keyRole: openai.RoleAssistant,
			keyContent: []any{outputText(res.content)},
		})
	}
	for _, tc := range res.calls {
		items = append(items, map[string]any{
			keyType: "function_call", "id": "fc_" + textutil.RandHex(12), keyStatus: "completed",
			"call_id": tc.ID, keyName: tc.Function.Name, "arguments": tc.Function.Arguments,
		})
	}

	return items
}

func outputText(text string) map[string]any {
	return map[string]any{keyType: "output_text", keyText: text, "annotations": []any{}}
}

// responseBody is a response object; res (for usage) and error may be nil. Like
// OpenAI, it echoes the request's tool settings (required by strict clients).
func responseBody(req *openai.ChatRequest, id string, created int64, status string, output []map[string]any, res *result, errObj any) map[string]any {
	tools := make([]any, 0, len(req.Tools))
	for _, t := range req.Tools {
		var params any // absent parameters: null, not an empty (unencodable) raw value
		if len(t.Function.Parameters) > 0 {
			params = t.Function.Parameters
		}
		tools = append(tools, map[string]any{
			keyType: keyFunction, keyName: t.Function.Name, "description": t.Function.Description, "parameters": params, "strict": false,
		})
	}
	var choice any
	switch mode, name := req.ToolChoiceMode(); {
	case name != "":
		choice = map[string]any{keyType: keyFunction, keyName: name}
	default:
		choice = mode
	}
	m := map[string]any{
		"id": id, keyObject: keyResponse, "created_at": created, keyModel: req.Model, keyStatus: status,
		"output": output, "error": errObj, "incomplete_details": nil,
		"parallel_tool_calls": req.ParallelToolCalls == nil || *req.ParallelToolCalls, "tool_choice": choice, "tools": tools,
	}
	if output == nil {
		m["output"] = []any{}
	}
	if res != nil {
		u := res.usage
		m["usage"] = map[string]any{
			"input_tokens":          u.PromptTokens,
			"input_tokens_details":  map[string]any{"cached_tokens": u.PromptTokensDetails.CachedTokens, "cache_write_tokens": res.cacheWrite},
			"output_tokens":         u.CompletionTokens,
			"output_tokens_details": map[string]any{"reasoning_tokens": 0},
			"total_tokens":          u.TotalTokens,
		}
	}

	return m
}

// responsesStream emits a finished round as the Responses event sequence:
// created, in_progress, then per item added → delta → done, then completed.
func responsesStream(s sse, req *openai.ChatRequest, res result) {
	id, created, seq := "resp_"+textutil.RandHex(12), time.Now().Unix(), 0
	emit := func(typ string, m map[string]any) {
		m[keyType], m["sequence_number"] = typ, seq
		seq++
		s.send(typ, m)
	}
	pending := responseBody(req, id, created, "in_progress", nil, nil, nil)
	emit("response.created", map[string]any{keyResponse: pending})
	emit("response.in_progress", map[string]any{keyResponse: pending})
	items := responseItems(res)
	for i, item := range items {
		added := maps.Clone(item)
		added[keyStatus] = "in_progress"
		at := map[string]any{"item_id": item["id"], keyOutIdx: i}
		ev := func(extra map[string]any) map[string]any {
			m := maps.Clone(at)
			maps.Copy(m, extra)

			return m
		}
		if item[keyType] == keyMessage {
			added[keyContent] = []any{}
			emit("response.output_item.added", map[string]any{keyOutIdx: i, keyItem: added})
			emit("response.content_part.added", ev(map[string]any{keyPartIdx: 0, "part": outputText("")}))
			emit("response.output_text.delta", ev(map[string]any{keyPartIdx: 0, keyDelta: res.content, "logprobs": []any{}}))
			emit("response.output_text.done", ev(map[string]any{keyPartIdx: 0, keyText: res.content, "logprobs": []any{}}))
			emit("response.content_part.done", ev(map[string]any{keyPartIdx: 0, "part": outputText(res.content)}))
		} else {
			added["arguments"] = ""
			emit("response.output_item.added", map[string]any{keyOutIdx: i, keyItem: added})
			emit("response.function_call_arguments.delta", ev(map[string]any{keyDelta: item["arguments"]}))
			emit("response.function_call_arguments.done", ev(map[string]any{keyName: item[keyName], "arguments": item["arguments"]}))
		}
		emit("response.output_item.done", map[string]any{keyOutIdx: i, keyItem: item})
	}
	emit("response.completed", map[string]any{
		keyResponse: responseBody(req, id, created, "completed", items, &res, nil),
	})
}
