// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type sseEvent struct {
	name string
	data map[string]any
}

// parseSSE splits an Anthropic event stream into its events, failing on any
// event whose data line is not JSON.
func parseSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var out []sseEvent
	for _, block := range strings.Split(strings.TrimSpace(body), "\n\n") {
		var ev sseEvent
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				ev.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev.data); err != nil {
					t.Fatalf("event %q data is not JSON: %q", ev.name, line)
				}
			}
		}
		if ev.name != "" {
			out = append(out, ev)
		}
	}
	return out
}

func names(evs []sseEvent) string {
	n := make([]string, len(evs))
	for i, e := range evs {
		n[i] = e.name
	}
	return strings.Join(n, ",")
}

func TestAnthropicStreamTranslatesTextAndTools(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "claude-local")
	sw.Header().Set("Content-Type", "text/event-stream")
	sw.Header().Set("X-AI-Gateway-Upstream", "u1")
	sw.WriteHeader(http.StatusOK)

	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-9","model":"up","choices":[{"delta":{"content":"Check"}}]}`,
		`data: {"choices":[{"delta":{"content":"ing..."}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_weather","arguments":"{\"ci"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ty\":\"Edmonton\"}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":42,"completion_tokens":18}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")
	// Split mid-line to prove partial lines are carried between Writes.
	cut := len(stream) / 3
	_, _ = sw.Write([]byte(stream[:cut]))
	_, _ = sw.Write([]byte(stream[cut:]))
	sw.finish() // after [DONE]: must not emit a second ending

	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("code %d, content-type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("X-AI-Gateway-Upstream") != "u1" {
		t.Fatalf("gateway header not passed through: %v", rec.Header())
	}
	evs := parseSSE(t, rec.Body.String())
	want := "message_start,content_block_start,content_block_delta,content_block_delta,content_block_stop," +
		"content_block_start,content_block_delta,content_block_delta,content_block_stop,message_delta,message_stop"
	if got := names(evs); got != want {
		t.Fatalf("events\n got %s\nwant %s", got, want)
	}

	msg, _ := evs[0].data["message"].(map[string]any)
	if msg["id"] != "chatcmpl-9" || msg["model"] != "claude-local" || msg["role"] != "assistant" {
		t.Fatalf("message_start = %v", msg)
	}
	text := evs[2].data["delta"].(map[string]any)["text"].(string) + evs[3].data["delta"].(map[string]any)["text"].(string)
	if text != "Checking..." || evs[2].data["index"] != float64(0) {
		t.Fatalf("text deltas = %q at index %v", text, evs[2].data["index"])
	}
	tool := evs[5].data["content_block"].(map[string]any)
	if tool["type"] != "tool_use" || tool["id"] != "call_1" || tool["name"] != "get_weather" || evs[5].data["index"] != float64(1) {
		t.Fatalf("tool block start = %v", evs[5].data)
	}
	args := evs[6].data["delta"].(map[string]any)["partial_json"].(string) + evs[7].data["delta"].(map[string]any)["partial_json"].(string)
	var input map[string]string
	if err := json.Unmarshal([]byte(args), &input); err != nil || input["city"] != "Edmonton" {
		t.Fatalf("tool input %q: %v", args, err)
	}
	md := evs[9].data
	if md["delta"].(map[string]any)["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %v", md["delta"])
	}
	usage := md["usage"].(map[string]any)
	if usage["input_tokens"] != float64(42) || usage["output_tokens"] != float64(18) {
		t.Fatalf("usage = %v", usage)
	}
}

func TestAnthropicStreamPassesErrorsThrough(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "m")
	sw.Header().Set("Content-Type", "application/json")
	sw.WriteHeader(http.StatusServiceUnavailable)
	_, _ = sw.Write([]byte(`{"error":{"message":"busy"}}`))
	sw.finish()

	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"error":{"message":"busy"}}` {
		t.Fatalf("error not passed through: %d %q", rec.Code, rec.Body.String())
	}
}

func TestAnthropicStreamReplaysWholeJSON(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "m")
	sw.Header().Set("Content-Type", "application/json")
	sw.WriteHeader(http.StatusOK)
	_, _ = sw.Write([]byte(`{"id":"c1","choices":[{"finish_reason":"length","message":{"role":"assistant","content":"Hello"}}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`))
	sw.finish()

	evs := parseSSE(t, rec.Body.String())
	want := "message_start,content_block_start,content_block_delta,content_block_stop,message_delta,message_stop"
	if got := names(evs); got != want {
		t.Fatalf("events\n got %s\nwant %s", got, want)
	}
	if evs[2].data["delta"].(map[string]any)["text"] != "Hello" {
		t.Fatalf("text = %v", evs[2].data)
	}
	md := evs[4].data
	if md["delta"].(map[string]any)["stop_reason"] != "max_tokens" || md["usage"].(map[string]any)["output_tokens"] != float64(2) {
		t.Fatalf("message_delta = %v", md)
	}
}

func TestAnthropicStreamEmptyUpstreamStillEnds(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "m")
	sw.Header().Set("Content-Type", "text/event-stream")
	sw.WriteHeader(http.StatusOK)
	sw.finish() // upstream closed with no chunks and no [DONE]

	if got := names(parseSSE(t, rec.Body.String())); got != "message_start,message_delta,message_stop" {
		t.Fatalf("events = %s", got)
	}
}

func TestAnthropicToOpenAIStreamRequestsUsage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		stream     bool
		wantOption bool
	}{
		{"non-stream", false, false},
		{"stream asks for a usage chunk", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, err := AnthropicToOpenAI(AnthropicMessagesRequest{
				Model: "m", Stream: tc.stream,
				Messages: []anthropicMsg{{Role: "user", Content: json.RawMessage(`"hi"`)}},
			})
			if err != nil {
				t.Fatalf("AnthropicToOpenAI: %v", err)
			}
			var out map[string]any
			_ = json.Unmarshal(b, &out)
			if out["stream"] != tc.stream {
				t.Fatalf("stream = %v, want %v", out["stream"], tc.stream)
			}
			_, has := out["stream_options"]
			if has != tc.wantOption {
				t.Fatalf("stream_options present = %v, want %v (%s)", has, tc.wantOption, b)
			}
		})
	}
}
