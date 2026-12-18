// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAnthropicTranslationRoundTrip(t *testing.T) {
	reqJSON := `{
		"model": "qwen-72gb",
		"max_tokens": 256,
		"system": [{"type": "text", "text": "Be concise."}],
		"tools": [{"name": "get_weather", "description": "Weather", "input_schema": {"type": "object"}}],
		"messages": [
			{"role": "user", "content": "Weather in Edmonton?"},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "tu_1", "name": "get_weather", "input": {"city": "Edmonton"}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_1", "content": "Sunny -5C"}]}
		]
	}`
	var areq AnthropicMessagesRequest
	if err := json.Unmarshal([]byte(reqJSON), &areq); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	oaiBytes, err := AnthropicToOpenAI(areq)
	if err != nil {
		t.Fatalf("AnthropicToOpenAI: %v", err)
	}
	oaiStr := string(oaiBytes)
	if !strings.Contains(oaiStr, `"Be concise."`) || !strings.Contains(oaiStr, `"tool_call_id":"tu_1"`) || !strings.Contains(oaiStr, `"get_weather"`) {
		t.Fatalf("unexpected OpenAI request: %s", oaiStr)
	}

	oaiResp := []byte(`{
		"id": "chatcmpl-123",
		"model": "qwen-72gb",
		"choices": [{
			"finish_reason": "tool_calls",
			"message": {
				"role": "assistant",
				"content": "Checking...",
				"tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\":\"Edmonton\"}"}}]
			}
		}],
		"usage": {"prompt_tokens": 42, "completion_tokens": 18}
	}`)
	anthBytes, err := OpenAIToAnthropic("qwen-72gb", oaiResp)
	if err != nil {
		t.Fatalf("OpenAIToAnthropic: %v", err)
	}
	anthStr := string(anthBytes)
	if !strings.Contains(anthStr, `"stop_reason":"tool_use"`) || !strings.Contains(anthStr, `"input_tokens":42`) || !strings.Contains(anthStr, `"output_tokens":18`) {
		t.Fatalf("unexpected Anthropic response: %s", anthStr)
	}
}
