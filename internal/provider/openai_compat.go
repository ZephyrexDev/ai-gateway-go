// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bufio"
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
	"github.com/JamesonRGrieve/ai-gateway-go/internal/usage"
)

// OpenAICompat proxies OpenAI-compatible /v1/chat/completions (including SSE
// streaming) and /v1/embeddings across a tiered, weighted, failover-capable pool.
type OpenAICompat struct {
	BaseProvider
	pool          *pool.Pool
	upstreamModel string
	apiKeyEnv     string
	client        *http.Client
}

// NewOpenAICompat builds an OpenAI-compatible provider backed by a tiered Pool.
func NewOpenAICompat(name string, m config.ModelConfig, httpClient *http.Client, tracker *usage.Tracker) (*OpenAICompat, error) {
	p, err := pool.New(m.Spec)
	if err != nil {
		return nil, fmt.Errorf("openai pool: %w", err)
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
			Model:   ModelInfo{ID: name, Object: "model", OwnedBy: "ai-gateway", Kind: "openai"},
			Tracker: tracker,
		},
		pool:          p,
		upstreamModel: m.UpstreamModel,
		apiKeyEnv:     m.APIKeyEnv,
		client:        c,
	}, nil
}

// PoolStatus returns live upstream pool metrics.
func (o *OpenAICompat) PoolStatus() []pool.UpstreamStatus { return o.pool.Status() }

func (o *OpenAICompat) buildPayload(rawBody []byte, targetModel string) []byte {
	modelName := targetModel
	if modelName == "" {
		modelName = o.upstreamModel
	}
	if modelName == "" {
		return rawBody
	}
	var obj map[string]any
	if json.Unmarshal(rawBody, &obj) != nil {
		return rawBody
	}
	obj["model"] = modelName
	if rewritten, err := json.Marshal(obj); err == nil {
		return rewritten
	}
	return rawBody
}

func (o *OpenAICompat) forward(w http.ResponseWriter, r *http.Request, kind, path string, rawBody []byte) {
	start := time.Now()
	tried := make(map[*pool.Upstream]struct{})
	maxAttempts := o.pool.MaxAttempts()
	var lastErr error
	var lastStatus int
	var lastURL string

	for attempt := range maxAttempts {
		u, done, err := o.pool.AdmitContext(r.Context(), tried)
		if err != nil {
			if errors.Is(err, pool.ErrBusy) {
				o.RecordUsage(r.Context(), kind, lastURL, http.StatusServiceUnavailable, start, 0, 0, 0, 0)
				WriteBusy(w, err.Error())
				return
			}
			if r.Context().Err() != nil {
				return
			}
			break
		}
		tried[u] = struct{}{}
		lastURL = u.URL

		payload := o.buildPayload(rawBody, u.ModelOverride)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, u.URL+path, bytes.NewReader(payload))
		if err != nil {
			done()
			lastErr = err
			lastStatus = http.StatusBadGateway
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		if o.apiKeyEnv != "" {
			if key := strings.TrimSpace(os.Getenv(o.apiKeyEnv)); key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
		}

		resp, err := o.client.Do(req)
		if err != nil {
			done()
			if r.Context().Err() != nil {
				return
			}
			o.pool.RecordFailure(u)
			lastErr = err
			lastStatus = http.StatusBadGateway
			continue
		}

		if isRetryableStatus(resp.StatusCode) && attempt+1 < maxAttempts {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			done()
			o.pool.RecordFailure(u)
			lastStatus = resp.StatusCode
			lastErr = fmt.Errorf("upstream %s %s -> %d", u.URL, path, resp.StatusCode)
			continue
		}

		if resp.StatusCode < 500 {
			o.pool.RecordSuccess(u)
		} else {
			o.pool.RecordFailure(u)
		}

		ct := resp.Header.Get("Content-Type")
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		if strings.Contains(ct, "text/event-stream") {
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(resp.StatusCode)
			flusher, canFlush := w.(http.Flusher)
			var pt, ctTok, tt int64
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
			for sc.Scan() {
				line := sc.Bytes()
				_, _ = w.Write(line)
				_, _ = w.Write([]byte("\n"))
				if canFlush {
					flusher.Flush()
				}
				if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
					trimmed := bytes.TrimSpace(data)
					if len(trimmed) > 0 && trimmed[0] == '{' {
						pTok, cTok, totTok := usage.ExtractOpenAIUsage(trimmed)
						if totTok > 0 || pTok > 0 || cTok > 0 {
							pt, ctTok, tt = pTok, cTok, totTok
						}
					}
				}
			}
			_ = resp.Body.Close()
			done()
			o.RecordUsage(r.Context(), kind, u.URL, resp.StatusCode, start, pt, ctTok, tt, 0)
			return
		}

		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		done()

		pt, ctTok, tt := usage.ExtractOpenAIUsage(body)
		billable := o.RecordUsage(r.Context(), kind, u.URL, resp.StatusCode, start, pt, ctTok, tt, 0)
		SetGatewayHeaders(w, o.Model.ID, u.URL, tt, billable)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
		return
	}

	if lastStatus == 0 {
		lastStatus = http.StatusBadGateway
	}
	msg := "all upstreams failed"
	if lastErr != nil {
		msg = lastErr.Error()
	}
	o.RecordUsage(r.Context(), kind, lastURL, lastStatus, start, 0, 0, 0, 0)
	WriteError(w, lastStatus, msg)
}

// HandleChat forwards /v1/chat/completions (streaming or non-streaming).
func (o *OpenAICompat) HandleChat(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	o.forward(w, r, "chat", "/v1/chat/completions", rawBody)
}

// HandleEmbeddings forwards /v1/embeddings.
func (o *OpenAICompat) HandleEmbeddings(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	o.forward(w, r, "embeddings", "/v1/embeddings", rawBody)
}
