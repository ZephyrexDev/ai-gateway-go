// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/pool"
)

// OpenAICompat proxies OpenAI-compatible /v1/chat/completions (including SSE
// streaming) and /v1/embeddings across a tiered pool (vLLM, llama-server,
// Ollama, OpenAI, or any OpenAI-compatible gateway).
type OpenAICompat struct {
	BaseProvider
	pool          *pool.Pool
	upstreamModel string
	apiKeyEnv     string
	client        *http.Client
}

// NewOpenAICompat builds an OpenAI-compatible provider backed by a tiered Pool.
func NewOpenAICompat(name string, m config.ModelConfig, httpClient *http.Client) (*OpenAICompat, error) {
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
	return &OpenAICompat{
		BaseProvider: BaseProvider{
			Model: ModelInfo{ID: name, Object: "model", OwnedBy: "ai-gateway", Kind: "openai"},
		},
		pool:          p,
		upstreamModel: m.UpstreamModel,
		apiKeyEnv:     m.APIKeyEnv,
		client:        c,
	}, nil
}

func (o *OpenAICompat) forward(w http.ResponseWriter, r *http.Request, path string, rawBody []byte) {
	u, done, err := o.pool.Admit()
	if err != nil {
		if errors.Is(err, pool.ErrBusy) {
			WriteBusy(w, err.Error())
			return
		}
		WriteError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	defer done()

	payload := rawBody
	if o.upstreamModel != "" {
		var obj map[string]any
		if json.Unmarshal(rawBody, &obj) == nil {
			obj["model"] = o.upstreamModel
			if rewritten, merr := json.Marshal(obj); merr == nil {
				payload = rewritten
			}
		}
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, u.URL+path, bytes.NewReader(payload))
	if err != nil {
		WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if o.apiKeyEnv != "" {
		if key := strings.TrimSpace(os.Getenv(o.apiKeyEnv)); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}

	resp, err := o.client.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		WriteError(w, http.StatusBadGateway, fmt.Sprintf("upstream %s: %v", path, err))
		return
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if strings.Contains(ct, "text/event-stream") {
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(resp.StatusCode)
		flusher, canFlush := w.(http.Flusher)
		buf := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
				if canFlush {
					flusher.Flush()
				}
			}
			if rerr != nil {
				break
			}
		}
		return
	}

	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// HandleChat forwards /v1/chat/completions (streaming or non-streaming).
func (o *OpenAICompat) HandleChat(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	o.forward(w, r, "/v1/chat/completions", rawBody)
}

// HandleEmbeddings forwards /v1/embeddings.
func (o *OpenAICompat) HandleEmbeddings(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	o.forward(w, r, "/v1/embeddings", rawBody)
}
