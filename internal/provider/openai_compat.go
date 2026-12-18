// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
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
	kind := m.Kind
	if kind == "" {
		kind = "openai"
	}
	return &OpenAICompat{
		BaseProvider: BaseProvider{
			Model:   ModelInfo{ID: name, Object: "model", OwnedBy: "ai-gateway", Kind: kind},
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

// HandleAudioSpeech forwards POST /v1/audio/speech (JSON -> binary audio stream).
func (o *OpenAICompat) HandleAudioSpeech(w http.ResponseWriter, r *http.Request, rawBody []byte) {
	o.forward(w, r, "audio_speech", "/v1/audio/speech", rawBody)
}

// rewriteMultipartModel rewrites the "model" form field in a multipart/form-data payload
// while preserving all file and text parts byte-for-byte.
func rewriteMultipartModel(rawBody []byte, contentType, targetModel string) ([]byte, string, error) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, "", fmt.Errorf("parse multipart content-type: %w", err)
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, "", errors.New("missing multipart boundary")
	}
	mr := multipart.NewReader(bytes.NewReader(rawBody), boundary)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", fmt.Errorf("read multipart part: %w", err)
		}
		if part.FormName() == "model" {
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
			if err := mw.WriteField("model", targetModel); err != nil {
				return nil, "", fmt.Errorf("write rewritten model field: %w", err)
			}
			continue
		}
		pw, err := mw.CreatePart(part.Header)
		if err != nil {
			_ = part.Close()
			return nil, "", fmt.Errorf("create multipart part: %w", err)
		}
		if _, err := io.Copy(pw, part); err != nil {
			_ = part.Close()
			return nil, "", fmt.Errorf("copy multipart part: %w", err)
		}
		_ = part.Close()
	}
	if err := mw.Close(); err != nil {
		return nil, "", fmt.Errorf("close multipart writer: %w", err)
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// HandleAudioMultipart forwards multipart/form-data audio endpoints
// (/v1/audio/transcriptions, /v1/audio/translations) across the upstream pool.
func (o *OpenAICompat) HandleAudioMultipart(w http.ResponseWriter, r *http.Request, kind, path string, rawBody []byte, contentType string) {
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

		payload := rawBody
		reqCT := contentType
		targetModel := u.ModelOverride
		if targetModel == "" {
			targetModel = o.upstreamModel
		}
		if targetModel != "" {
			if rewritten, newCT, rerr := rewriteMultipartModel(rawBody, contentType, targetModel); rerr == nil {
				payload = rewritten
				reqCT = newCT
			}
		}

		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, u.URL+path, bytes.NewReader(payload))
		if err != nil {
			done()
			lastErr = err
			lastStatus = http.StatusBadGateway
			continue
		}
		req.Header.Set("Content-Type", reqCT)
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

		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		done()

		ct := resp.Header.Get("Content-Type")
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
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

// FetchVoices proxies GET /v1/audio/voices from the first responsive upstream in o's pool.
func (o *OpenAICompat) FetchVoices(ctx context.Context) ([]byte, string, int, bool) {
	for _, st := range o.pool.Status() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, st.URL+"/v1/audio/voices", nil)
		if err != nil {
			continue
		}
		if o.apiKeyEnv != "" {
			if key := strings.TrimSpace(os.Getenv(o.apiKeyEnv)); key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
		}
		resp, err := o.client.Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			continue
		}
		if resp.StatusCode == http.StatusOK {
			ct := resp.Header.Get("Content-Type")
			if ct == "" {
				ct = "application/json"
			}
			return body, ct, resp.StatusCode, true
		}
	}
	return nil, "", 0, false
}
