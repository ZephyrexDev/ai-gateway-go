// SPDX-License-Identifier: AGPL-3.0-or-later

// Package provider defines the extensible AI model provider interface and registry
// (Bifrost-style multi-provider routing across OpenAI-compatible LLMs, SystemOne
// decision/embedding models, ComfyUI image workflows, and future native providers).
package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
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
	HandleChat(w http.ResponseWriter, r *http.Request, rawBody []byte)
	HandleEmbeddings(w http.ResponseWriter, r *http.Request, rawBody []byte)
	HandleImages(w http.ResponseWriter, r *http.Request, rawBody []byte)
	HandleSystemOne(w http.ResponseWriter, r *http.Request, rawBody []byte)
}

// BaseProvider supplies default "unsupported capability" responses so concrete
// providers only implement the methods they support.
type BaseProvider struct {
	Model ModelInfo
}

// Info returns the provider's ModelInfo.
func (b BaseProvider) Info() ModelInfo { return b.Model }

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

// Registry maps public model IDs to their Provider implementations.
type Registry struct {
	providers    map[string]Provider
	defaultImage string
}

// BuildRegistry constructs a Registry from GatewayConfig.
func BuildRegistry(cfg *config.GatewayConfig, httpClient *http.Client) (*Registry, error) {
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
			p, err = NewOpenAICompat(name, m, httpClient)
		case "decision", "embeddings", "":
			p, err = NewSystemOne(name, m, httpClient)
		case "comfyui":
			p, err = NewComfyUI(name, m, cfg.BaseDir, cfg.WorkflowsDir, httpClient)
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

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
