// SPDX-License-Identifier: AGPL-3.0-or-later

// Package provider defines the extensible AI model provider interface and registry
// (Bifrost-style multi-provider routing across OpenAI-compatible LLMs, SystemOne
// decision/embedding models, ComfyUI image workflows, and future native providers).
package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/auth"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/middleware"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/pool"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/usage"
)

// ModelInfo describes one model exposed on GET /v1/models.
type ModelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
	Kind    string `json:"kind,omitempty"`
}

// Provider handles one or more OpenAI-compatible AI capabilities for a registered model.
// Implement only the capabilities your backend supports; unsupported endpoints return 400.
type Provider interface {
	Info() ModelInfo
	PoolStatus() []pool.UpstreamStatus
	HandleChat(w http.ResponseWriter, r *http.Request, rawBody []byte)
	HandleEmbeddings(w http.ResponseWriter, r *http.Request, rawBody []byte)
	HandleImages(w http.ResponseWriter, r *http.Request, rawBody []byte)
	HandleSystemOne(w http.ResponseWriter, r *http.Request, rawBody []byte)
}

// BaseProvider supplies default "unsupported capability" responses so concrete
// providers only implement the methods they support.
type BaseProvider struct {
	Model   ModelInfo
	Tracker *usage.Tracker
}

// Info returns the provider's ModelInfo.
func (b BaseProvider) Info() ModelInfo { return b.Model }

// PoolStatus defaults to nil for pool-less providers.
func (b BaseProvider) PoolStatus() []pool.UpstreamStatus { return nil }

// HandleChat defaults to 400 unsupported.
func (b BaseProvider) HandleChat(w http.ResponseWriter, _ *http.Request, _ []byte) {
	WriteError(w, http.StatusBadRequest, fmt.Sprintf("model %q (%s) does not support /v1/chat/completions", b.Model.ID, b.Model.Kind))
}

// HandleEmbeddings defaults to 400 unsupported.
func (b BaseProvider) HandleEmbeddings(w http.ResponseWriter, _ *http.Request, _ []byte) {
	WriteError(w, http.StatusBadRequest, fmt.Sprintf("model %q (%s) does not support /v1/embeddings", b.Model.ID, b.Model.Kind))
}

// HandleImages defaults to 400 unsupported.
func (b BaseProvider) HandleImages(w http.ResponseWriter, _ *http.Request, _ []byte) {
	WriteError(w, http.StatusBadRequest, fmt.Sprintf("model %q (%s) does not support /v1/images/generations", b.Model.ID, b.Model.Kind))
}

// HandleSystemOne defaults to 400 unsupported.
func (b BaseProvider) HandleSystemOne(w http.ResponseWriter, _ *http.Request, _ []byte) {
	WriteError(w, http.StatusBadRequest, fmt.Sprintf("model %q (%s) does not support /v1/systemone", b.Model.ID, b.Model.Kind))
}

// RecordUsage emits a usage.Record if Tracker is configured and returns the computed Charge.
func (b BaseProvider) RecordUsage(ctx context.Context, kind, upstreamURL string, status int, start time.Time, promptTok, compTok, totalTok, images int64) float64 {
	if b.Tracker == nil {
		return 0
	}
	var keyID, client, team string
	var tags map[string]string
	if p := auth.FromContext(ctx); p != nil {
		keyID = p.KeyID
		client = p.Client
		team = p.Team
		tags = p.Tags
	}
	ch := b.Tracker.Record(usage.Record{
		RequestID:        middleware.RequestIDFromContext(ctx),
		KeyID:            keyID,
		Client:           client,
		Team:             team,
		Tags:             tags,
		Kind:             kind,
		ModelOrService:   b.Model.ID,
		UpstreamURL:      upstreamURL,
		Status:           status,
		LatencyMs:        time.Since(start).Milliseconds(),
		PromptTokens:     promptTok,
		CompletionTokens: compTok,
		TotalTokens:      totalTok,
		ImageCount:       images,
	})
	return ch.BillableUSD
}

// SetGatewayHeaders attaches standard routing and cost headers to w.
func SetGatewayHeaders(w http.ResponseWriter, model, upstreamURL string, totalTokens int64, billableUSD float64) {
	w.Header().Set("X-AI-Gateway-Model", model)
	if upstreamURL != "" {
		w.Header().Set("X-AI-Gateway-Upstream", upstreamURL)
	}
	if totalTokens > 0 {
		w.Header().Set("X-AI-Gateway-Tokens", fmt.Sprintf("%d", totalTokens))
	}
	if billableUSD > 0 {
		w.Header().Set("X-AI-Gateway-Cost-USD", fmt.Sprintf("%.6f", billableUSD))
	}
}

// Registry maps public model IDs to their Provider implementations.
type Registry struct {
	providers    map[string]Provider
	defaultImage string
}

// BuildRegistry constructs a Registry from GatewayConfig.
func BuildRegistry(cfg *config.GatewayConfig, httpClient *http.Client, tracker *usage.Tracker) (*Registry, error) {
	reg := &Registry{
		providers:    make(map[string]Provider, len(cfg.Models)),
		defaultImage: cfg.DefaultImage,
	}
	for name, m := range cfg.Models {
		var (
			p   Provider
			err error
		)
		switch m.Kind {
		case "openai":
			p, err = NewOpenAICompat(name, m, httpClient, tracker)
		case "decision", "embeddings", "":
			p, err = NewSystemOne(name, m, httpClient, tracker)
		case "comfyui":
			p, err = NewComfyUI(name, m, cfg.BaseDir, cfg.WorkflowsDir, httpClient, tracker)
		default:
			return nil, fmt.Errorf("model %q: unsupported kind %q", name, m.Kind)
		}
		if err != nil {
			return nil, fmt.Errorf("model %q: %w", name, err)
		}
		reg.providers[name] = p
	}
	return reg, nil
}

// Get looks up a provider by public model ID.
func (r *Registry) Get(model string) (Provider, bool) {
	p, ok := r.providers[model]
	return p, ok
}

// DefaultImageModel returns the configured default image model ID.
func (r *Registry) DefaultImageModel() string { return r.defaultImage }

// SingleDecisionModel returns the sole decision model if exactly one exists.
func (r *Registry) SingleDecisionModel() (Provider, bool) {
	var found Provider
	for _, p := range r.providers {
		if p.Info().Kind == "decision" {
			if found != nil {
				return nil, false
			}
			found = p
		}
	}
	return found, found != nil
}

// List returns all registered models sorted by ID.
func (r *Registry) List() []ModelInfo {
	out := make([]ModelInfo, 0, len(r.providers))
	for _, p := range r.providers {
		out = append(out, p.Info())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// PoolStatuses returns live per-model pool upstream snapshots.
func (r *Registry) PoolStatuses() map[string][]pool.UpstreamStatus {
	out := make(map[string][]pool.UpstreamStatus, len(r.providers))
	for id, p := range r.providers {
		if st := p.PoolStatus(); len(st) > 0 {
			out[id] = st
		}
	}
	return out
}

// WriteJSON writes a JSON response with status code.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// WriteError writes an OpenAI-formatted JSON error response.
func WriteError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": "invalid_request_error"},
	})
}

// WriteBusy responds with 503 + Retry-After when an upstream pool is saturated.
func WriteBusy(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", "1")
	WriteError(w, http.StatusServiceUnavailable, msg)
}

func isRetryableStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
