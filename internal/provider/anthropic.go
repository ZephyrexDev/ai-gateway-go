// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
)

// AnthropicMessagesRequest is the subset of Anthropic's POST /v1/messages body
// translated onto OpenAI-compatible backends (so Claude Code and Anthropic SDKs
// can run through ai-gateway-go with full failover, ACLs, and billing).
type AnthropicMessagesRequest struct {
	Model         string          `json:"model"`
	MaxTokens     int             `json:"max_tokens,omitempty"`
	System        json.RawMessage `json:"system,omitempty"`
	Messages      []anthropicMsg  `json:"messages"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	Tools         []anthropicTool `json:"tools,omitempty"`
	Stream        bool            `json:"stream,omitempty"`
}

type anthropicMsg struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
}

func extractAnthropicSystem(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

// AnthropicToOpenAI converts an Anthropic /v1/messages request into an OpenAI
// /v1/chat/completions JSON body.
func AnthropicToOpenAI(req AnthropicMessagesRequest) ([]byte, error) {
	var msgs []map[string]any
	if sys := extractAnthropicSystem(req.System); sys != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": sys})
	}
	for _, m := range req.Messages {
		var plain string
		if json.Unmarshal(m.Content, &plain) == nil {
			msgs = append(msgs, map[string]any{"role": m.Role, "content": plain})
			continue
		}
		var blocks []map[string]any
		if err := json.Unmarshal(m.Content, &blocks); err != nil {
			return nil, fmt.Errorf("invalid anthropic message content: %w", err)
		}
		var textParts []string
		var toolCalls []map[string]any
		var toolResults []map[string]any
		for _, blk := range blocks {
			switch blk["type"] {
			case "text":
				if t, _ := blk["text"].(string); t != "" {
					textParts = append(textParts, t)
				}
			case "tool_use":
				argsJSON, _ := json.Marshal(blk["input"])
				toolCalls = append(toolCalls, map[string]any{
					"id":   blk["id"],
					"type": "function",
					"function": map[string]any{
						"name":      blk["name"],
						"arguments": string(argsJSON),
					},
				})
			case "tool_result":
				contentStr := ""
				if s, ok := blk["content"].(string); ok {
					contentStr = s
				} else if b, err := json.Marshal(blk["content"]); err == nil {
					contentStr = string(b)
				}
				toolResults = append(toolResults, map[string]any{
					"role":         "tool",
					"tool_call_id": blk["tool_use_id"],
					"content":      contentStr,
				})
			}
		}
		if len(textParts) > 0 || len(toolCalls) > 0 {
			entry := map[string]any{"role": m.Role, "content": strings.Join(textParts, "\n")}
			if len(toolCalls) > 0 {
				entry["tool_calls"] = toolCalls
			}
			msgs = append(msgs, entry)
		}
		msgs = append(msgs, toolResults...)
	}

	out := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   req.Stream,
	}
	if req.Stream {
		// Ask for a final usage chunk so a streamed call is still billed.
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	if req.MaxTokens > 0 {
		out["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		out["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		out["top_p"] = *req.TopP
	}
	if len(req.StopSequences) > 0 {
		out["stop"] = req.StopSequences
	}
	if len(req.Tools) > 0 {
		oaiTools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			oaiTools = append(oaiTools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  t.InputSchema,
				},
			})
		}
		out["tools"] = oaiTools
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("encode openai request: %w", err)
	}
	return b, nil
}

// OpenAIToAnthropic translates an OpenAI /v1/chat/completions JSON body into
// Anthropic's /v1/messages JSON response shape.
func OpenAIToAnthropic(model string, raw []byte) ([]byte, error) {
	var oai struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &oai); err != nil {
		return nil, fmt.Errorf("decode openai response: %w", err)
	}
	var content []map[string]any
	stopReason := "end_turn"
	if len(oai.Choices) > 0 {
		ch := oai.Choices[0]
		if ch.Message.Content != "" {
			content = append(content, map[string]any{"type": "text", "text": ch.Message.Content})
		}
		for _, tc := range ch.Message.ToolCalls {
			var inp any = map[string]any{}
			if tc.Function.Arguments != "" {
				_ = json.Unmarshal([]byte(tc.Function.Arguments), &inp)
			}
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    tc.ID,
				"name":  tc.Function.Name,
				"input": inp,
			})
		}
		switch ch.FinishReason {
		case "tool_calls":
			stopReason = "tool_use"
		case "length":
			stopReason = "max_tokens"
		}
	}
	if content == nil {
		content = []map[string]any{}
	}
	respModel := model
	if respModel == "" {
		respModel = oai.Model
	}
	id := oai.ID
	if id == "" {
		id = "msg_gateway"
	}
	out := map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         respModel,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":  oai.Usage.PromptTokens,
			"output_tokens": oai.Usage.CompletionTokens,
		},
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("encode anthropic response: %w", err)
	}
	return b, nil
}

// ServeAnthropicViaChat adapts an Anthropic /v1/messages request onto any Provider's HandleChat.
func ServeAnthropicViaChat(w http.ResponseWriter, r *http.Request, p Provider, rawBody []byte) {
	var areq AnthropicMessagesRequest
	if err := json.Unmarshal(rawBody, &areq); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	oaiBody, err := AnthropicToOpenAI(areq)
	if err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if areq.Stream {
		sw := newAnthropicStreamWriter(w, areq.Model)
		p.HandleChat(sw, r, oaiBody)
		sw.finish()
		return
	}
	rec := httptest.NewRecorder()
	p.HandleChat(rec, r, oaiBody)
	for k, vals := range rec.Header() {
		if strings.HasPrefix(k, "X-Ai-Gateway-") || strings.HasPrefix(k, "X-AI-Gateway-") || k == "Retry-After" {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
	}
	if rec.Code >= 300 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	anthBody, err := OpenAIToAnthropic(areq.Model, rec.Body.Bytes())
	if err != nil {
		WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(anthBody)
}
