// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// anthropicStreamWriter sits between a provider's HandleChat (which speaks
// OpenAI chat completions) and an Anthropic /v1/messages client that asked
// for stream:true. It translates as the chunks arrive:
//
//	OpenAI SSE chunks          Anthropic SSE events
//	first chunk             -> message_start
//	delta.content           -> text content block (content_block_start/delta)
//	delta.tool_calls[i]     -> tool_use content block, input_json_delta
//	finish_reason / usage   -> message_delta (stop_reason, usage)
//	[DONE] or end of body   -> content_block_stop, message_delta, message_stop
//
// An upstream error (status >= 300) passes straight through with its status,
// so a fallback chain still sees a 5xx and tries the next model. An upstream
// that answers 200 with a whole JSON body instead of a stream is converted to
// the same event sequence once it ends.
type anthropicStreamWriter struct {
	w     http.ResponseWriter
	model string

	header http.Header
	status int
	mode   streamMode

	pending []byte       // partial SSE line carried between Writes
	jsonBuf bytes.Buffer // a non-stream 200 body, converted at finish

	started  bool
	done     bool
	nextIdx  int         // next Anthropic content block index
	open     string      // "", "text" or "tool": the open content block
	openIdx  int         // index of the open block
	toolIdx  map[int]int // OpenAI tool_calls index -> Anthropic block index
	stop     string
	inTok    int64
	outTok   int64
	gotUsage bool
}

type streamMode int

const (
	modeUndecided streamMode = iota
	modeSSE                  // translating an upstream event stream
	modeJSON                 // buffering a whole 200 JSON body
	modeError                // passing an upstream error through
)

func newAnthropicStreamWriter(w http.ResponseWriter, model string) *anthropicStreamWriter {
	return &anthropicStreamWriter{w: w, model: model, header: make(http.Header), toolIdx: map[int]int{}}
}

func (s *anthropicStreamWriter) Header() http.Header { return s.header }

func (s *anthropicStreamWriter) WriteHeader(code int) {
	if s.status != 0 {
		return
	}
	s.status = code
	for k, vals := range s.header {
		if strings.HasPrefix(strings.ToLower(k), "x-ai-gateway-") || k == "Retry-After" {
			for _, v := range vals {
				s.w.Header().Add(k, v)
			}
		}
	}
	switch {
	case code >= http.StatusMultipleChoices:
		s.mode = modeError
		s.w.Header().Set("Content-Type", "application/json")
		s.w.WriteHeader(code)
	case strings.Contains(s.header.Get("Content-Type"), "text/event-stream"):
		s.mode = modeSSE
		s.beginStream()
	default:
		s.mode = modeJSON
	}
}

func (s *anthropicStreamWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.WriteHeader(http.StatusOK)
	}
	switch s.mode {
	case modeError:
		n, err := s.w.Write(p)
		if err != nil {
			return n, fmt.Errorf("write upstream error body: %w", err)
		}
		return n, nil
	case modeJSON:
		_, _ = s.jsonBuf.Write(p) // bytes.Buffer.Write never returns an error
	case modeSSE:
		s.pending = append(s.pending, p...)
		for {
			i := bytes.IndexByte(s.pending, '\n')
			if i < 0 {
				break
			}
			// Take the line off before handling it: a [DONE] line runs
			// finish(), which drains what is still pending.
			line := s.pending[:i]
			s.pending = s.pending[i+1:]
			s.handleLine(line)
		}
	case modeUndecided:
	}
	return len(p), nil
}

// Flush is a no-op: every translated event is flushed as it is written.
func (s *anthropicStreamWriter) Flush() {}

func (s *anthropicStreamWriter) beginStream() {
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.WriteHeader(http.StatusOK)
}

func (s *anthropicStreamWriter) emit(event string, payload map[string]any) {
	payload["type"] = event
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, b)
	if fl, ok := s.w.(http.Flusher); ok {
		fl.Flush()
	}
}

type openAIStreamChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

func (s *anthropicStreamWriter) handleLine(line []byte) {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("[DONE]")) {
		s.pending = nil // nothing after [DONE] is content
		s.finish()
		return
	}
	var c openAIStreamChunk
	if json.Unmarshal(data, &c) != nil {
		return
	}
	s.handleChunk(c)
}

func (s *anthropicStreamWriter) start(id, upstreamModel string) {
	if s.started {
		return
	}
	s.started = true
	if id == "" {
		id = "msg_gateway"
	}
	model := s.model
	if model == "" {
		model = upstreamModel
	}
	s.emit("message_start", map[string]any{"message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
	}})
}

func (s *anthropicStreamWriter) handleChunk(c openAIStreamChunk) {
	if s.done {
		return
	}
	s.start(c.ID, c.Model)
	if c.Usage != nil {
		s.inTok, s.outTok, s.gotUsage = c.Usage.PromptTokens, c.Usage.CompletionTokens, true
	}
	if len(c.Choices) == 0 {
		return
	}
	ch := c.Choices[0]
	if ch.Delta.Content != "" {
		s.textDelta(ch.Delta.Content)
	}
	for _, tc := range ch.Delta.ToolCalls {
		idx, known := s.toolIdx[tc.Index]
		if !known {
			s.closeOpen()
			idx = s.nextIdx
			s.nextIdx++
			s.toolIdx[tc.Index] = idx
			s.open, s.openIdx = "tool", idx
			s.emit("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{
				"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": map[string]any{},
			}})
		}
		if tc.Function.Arguments != "" {
			s.emit("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{
				"type": "input_json_delta", "partial_json": tc.Function.Arguments,
			}})
		}
	}
	if ch.FinishReason != "" {
		s.stop = anthropicStopReason(ch.FinishReason)
	}
}

func (s *anthropicStreamWriter) textDelta(text string) {
	if s.open != "text" {
		s.closeOpen()
		s.open, s.openIdx = "text", s.nextIdx
		s.nextIdx++
		s.emit("content_block_start", map[string]any{"index": s.openIdx, "content_block": map[string]any{
			"type": "text", "text": "",
		}})
	}
	s.emit("content_block_delta", map[string]any{"index": s.openIdx, "delta": map[string]any{
		"type": "text_delta", "text": text,
	}})
}

func (s *anthropicStreamWriter) closeOpen() {
	if s.open == "" {
		return
	}
	s.emit("content_block_stop", map[string]any{"index": s.openIdx})
	s.open = ""
}

// finish ends the Anthropic stream. ServeAnthropicViaChat calls it after
// HandleChat returns; an upstream [DONE] calls it earlier. It runs once.
func (s *anthropicStreamWriter) finish() {
	if s.done {
		return
	}
	switch s.mode {
	case modeSSE:
		if len(bytes.TrimSpace(s.pending)) > 0 {
			line := s.pending
			s.pending = nil
			s.handleLine(line)
			if s.done {
				return
			}
		}
	case modeJSON:
		s.beginStream()
		s.replayJSON()
	case modeUndecided, modeError:
		s.done = true
		return
	}
	s.done = true
	s.start("", "")
	s.closeOpen()
	stop := s.stop
	if stop == "" {
		stop = "end_turn"
	}
	usage := map[string]any{"output_tokens": s.outTok}
	if s.gotUsage {
		usage["input_tokens"] = s.inTok
	}
	s.emit("message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": usage,
	})
	s.emit("message_stop", map[string]any{})
}

// replayJSON turns a whole OpenAI completion into the stream's content blocks.
func (s *anthropicStreamWriter) replayJSON() {
	anth, err := OpenAIToAnthropic(s.model, s.jsonBuf.Bytes())
	if err != nil {
		return
	}
	var msg struct {
		ID         string           `json:"id"`
		Model      string           `json:"model"`
		Content    []map[string]any `json:"content"`
		StopReason string           `json:"stop_reason"`
		Usage      struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(anth, &msg) != nil {
		return
	}
	s.start(msg.ID, msg.Model)
	for _, blk := range msg.Content {
		switch blk["type"] {
		case "text":
			text, _ := blk["text"].(string)
			s.textDelta(text)
		case "tool_use":
			s.closeOpen()
			s.open, s.openIdx = "tool", s.nextIdx
			s.nextIdx++
			s.emit("content_block_start", map[string]any{"index": s.openIdx, "content_block": map[string]any{
				"type": "tool_use", "id": blk["id"], "name": blk["name"], "input": map[string]any{},
			}})
			if in, err := json.Marshal(blk["input"]); err == nil {
				s.emit("content_block_delta", map[string]any{"index": s.openIdx, "delta": map[string]any{
					"type": "input_json_delta", "partial_json": string(in),
				}})
			}
		}
	}
	s.stop = msg.StopReason
	s.inTok, s.outTok, s.gotUsage = msg.Usage.InputTokens, msg.Usage.OutputTokens, true
}

func anthropicStopReason(finish string) string {
	switch finish {
	case "tool_calls":
		return "tool_use"
	case "length":
		return "max_tokens"
	default:
		return "end_turn"
	}
}
