// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/pool"
)

// SystemOne serves llama-server decision models (/v1/systemone via chat
// completions or natively) and llama-server embeddings (/v1/embeddings),
// backed by a tiered Pool with max_in_flight admission control.
type SystemOne struct {
	BaseProvider
	kind   string
	pool   *pool.Pool
	client *http.Client
}

// NewSystemOne constructs a decision or embeddings provider.
func NewSystemOne(name string, m config.ModelConfig, httpClient *http.Client) (*SystemOne, error) {
	kind := m.Kind
	if kind == "" {
		kind = "decision"
	}
	if kind != "decision" && kind != "embeddings" {
		return nil, fmt.Errorf("kind %q is not decision or embeddings", kind)
	}
	p, err := pool.New(m.Spec)
	if err != nil {
		return nil, err
	}
	c := httpClient
	if c == nil {
		timeout := 120 * time.Second
		if m.TimeoutSec > 0 {
			timeout = time.Duration(m.TimeoutSec * float64(time.Second))
		}
		c = &http.Client{Timeout: timeout}
	}
	return &SystemOne{
		BaseProvider: BaseProvider{
			Model: ModelInfo{ID: name, Object: "model", OwnedBy: "systemone", Kind: kind},
		},
		kind:   kind,
		pool:   p,
		client: c,
	}, nil
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func (m chatMessage) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(m.Content, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

type systemOneChatReq struct {
	Model     string         `json:"model"`
	Messages  []chatMessage  `json:"messages"`
	Stream    bool           `json:"stream"`
	SystemOne map[string]any `json:"systemone"`
}

func extractDecisionBody(req systemOneChatReq) (map[string]any, error) {
	body := req.SystemOne
	last := -1
	if body == nil {
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == "user" {
				last = i
				break
			}
		}
		if last < 0 {
			return nil, errors.New(`no user message; send {"state": ..., "questions": {...}} as the last user message, or a top-level "systemone" object`)
		}
		txt := strings.TrimSpace(req.Messages[last].text())
		txt = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(txt, "```json"), "```"), "```")
		if err := json.Unmarshal([]byte(strings.TrimSpace(txt)), &body); err != nil || body == nil {
			return nil, errors.New(`the last user message must be a JSON object {"state": ..., "questions": {...}} for a decision model`)
		}
	}
	if _, ok := body["questions"].(map[string]any); !ok {
		return nil, errors.New(`the decision request needs a "questions" object (noul / choice / score questions)`)
	}
	if _, ok := body["state"]; !ok {
		var b strings.Builder
		for i, m := range req.Messages {
			if i == last {
				continue
			}
			if t := strings.TrimSpace(m.text()); t != "" {
				if b.Len() > 0 {
					b.WriteString("\n\n")
				}
				b.WriteString(t)
			}
		}
		if b.Len() > 0 {
			body["state"] = b.String()
		} else {
			body["state"] = nil
		}
	}
	return body, nil
}

func (s *SystemOne) callUpstreamDecision(ctx context.Context, body map[string]any) (json.RawMessage, int, error) {
	b, _ := json.Marshal(body)
	u, done, err := s.pool.Admit()
	if err != nil {
		return nil, http.StatusServiceUnavailable, err
	}
	defer done()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.URL+"/v1/systemone", bytes.NewReader(b))
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("llama-server /v1/systemone -> %d: %s", resp.StatusCode, truncate(string(data), 400))
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("llama-server returned non-JSON: %s", truncate(string(data), 200))
	}
	out["model"] = s.Model.ID
	data, _ = json.Marshal(out)
	return data, http.StatusOK, nil
}

// HandleChat exposes decision models over OpenAI /v1/chat/completions (sync or SSE).
func (s *SystemOne) HandleChat(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	if s.kind != "decision" {
		WriteError(w, http.StatusBadRequest, fmt.Sprintf("model %q is an embeddings model; use POST /v1/embeddings", s.Model.ID))
		return
	}
	var req systemOneChatReq
	if err := json.Unmarshal(rawBody, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	body, err := extractDecisionBody(req)
	if err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	answer, status, err := s.callUpstreamDecision(r.Context(), body)
	switch {
	case errors.Is(err, pool.ErrBusy):
		WriteBusy(w, err.Error())
		return
	case err != nil && r.Context().Err() != nil:
		return
	case err != nil:
		slog.Error("systemone decision failed", "model", s.Model.ID, "err", err)
		WriteError(w, status, err.Error())
		return
	}

	id := fmt.Sprintf("chatcmpl-so-%d", time.Now().UnixNano())
	created := time.Now().Unix()
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		chunk := func(delta map[string]any, finish any) {
			b, _ := json.Marshal(map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": created, "model": s.Model.ID,
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		}
		chunk(map[string]any{"role": "assistant", "content": string(answer)}, nil)
		chunk(map[string]any{}, "stop")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": s.Model.ID,
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": string(answer)},
		}},
		"usage": map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	})
}

// HandleSystemOne passes native /v1/systemone payloads directly through.
func (s *SystemOne) HandleSystemOne(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	if s.kind != "decision" {
		WriteError(w, http.StatusBadRequest, fmt.Sprintf("model %q is not a decision model", s.Model.ID))
		return
	}
	var body map[string]any
	if err := json.Unmarshal(rawBody, &body); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	delete(body, "model")
	answer, status, err := s.callUpstreamDecision(r.Context(), body)
	switch {
	case errors.Is(err, pool.ErrBusy):
		WriteBusy(w, err.Error())
		return
	case err != nil && r.Context().Err() != nil:
		return
	case err != nil:
		WriteError(w, status, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(answer)
}

// HandleEmbeddings forwards /v1/embeddings through the tiered pool and rewrites model ID.
func (s *SystemOne) HandleEmbeddings(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	if s.kind != "embeddings" {
		WriteError(w, http.StatusBadRequest, fmt.Sprintf("model %q is not an embeddings model", s.Model.ID))
		return
	}
	u, done, err := s.pool.Admit()
	if err != nil {
		WriteBusy(w, err.Error())
		return
	}
	defer done()

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, u.URL+"/v1/embeddings", bytes.NewReader(rawBody))
	if err != nil {
		WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if resp.StatusCode >= 300 || json.Unmarshal(data, &out) != nil {
		WriteError(w, http.StatusBadGateway, fmt.Sprintf("llama-server /v1/embeddings -> %d: %s", resp.StatusCode, truncate(string(data), 300)))
		return
	}
	out["model"] = s.Model.ID
	WriteJSON(w, http.StatusOK, out)
}
