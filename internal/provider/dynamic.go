// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/pool"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/usage"
)

const defaultDiscoveryTTL = 30 * time.Second

// PrefixProvider represents a dynamic OpenAI-compatible provider namespace
// (e.g. "24gb", "72gb", "72gb-vllm", "speaches") that serves "<name>/<model>"
// requests through a shared pool and live-discovers models from GET /v1/models.
type PrefixProvider struct {
	name            string
	pool            *pool.Pool
	apiKeyEnv       string
	client          *http.Client
	tracker         *usage.Tracker
	stripPrefix     bool
	discoveryTTL    time.Duration
	disableDiscover bool

	mu       sync.RWMutex
	cached   []ModelInfo
	cachedAt time.Time
}

// NewPrefixProvider constructs a dynamic PrefixProvider from ProviderConfig.
func NewPrefixProvider(name string, cfg config.ProviderConfig, httpClient *http.Client, tracker *usage.Tracker) (*PrefixProvider, error) {
	p, err := pool.New(cfg.Spec)
	if err != nil {
		return nil, fmt.Errorf("provider %q pool: %w", name, err)
	}
	c := httpClient
	if c == nil {
		timeout := 120 * time.Second
		if cfg.TimeoutSec > 0 {
			timeout = time.Duration(cfg.TimeoutSec * float64(time.Second))
		}
		c = &http.Client{Timeout: timeout}
	}
	ttl := defaultDiscoveryTTL
	disable := false
	if cfg.DiscoveryTTLSec < 0 {
		disable = true
	} else if cfg.DiscoveryTTLSec > 0 {
		ttl = time.Duration(cfg.DiscoveryTTLSec * float64(time.Second))
	}
	return &PrefixProvider{
		name:            name,
		pool:            p,
		apiKeyEnv:       cfg.APIKeyEnv,
		client:          c,
		tracker:         tracker,
		stripPrefix:     cfg.ShouldStripPrefix(),
		discoveryTTL:    ttl,
		disableDiscover: disable,
	}, nil
}

// Name returns the provider prefix (e.g. "24gb").
func (pp *PrefixProvider) Name() string { return pp.name }

// PoolStatus returns live pool status for all upstreams in this provider namespace.
func (pp *PrefixProvider) PoolStatus() []pool.UpstreamStatus { return pp.pool.Status() }

// ForModel returns a lightweight Provider bound to pp's shared pool for one "<provider>/<model>" ID.
func (pp *PrefixProvider) ForModel(publicID, rawModel string) Provider {
	upstreamModel := publicID
	if pp.stripPrefix && rawModel != "" {
		upstreamModel = rawModel
	}
	return &OpenAICompat{
		BaseProvider: BaseProvider{
			Model: ModelInfo{
				ID:      publicID,
				Object:  "model",
				OwnedBy: pp.name,
				Kind:    "openai",
			},
			Tracker: pp.tracker,
		},
		pool:          pp.pool,
		upstreamModel: upstreamModel,
		apiKeyEnv:     pp.apiKeyEnv,
		client:        pp.client,
	}
}

// DiscoverModels queries GET /v1/models from the provider's upstreams (with TTL caching)
// and prefixes each discovered model ID with "<name>/". If all upstreams are unreachable
// (e.g. a mutually exclusive GPU tier is stopped), it returns nil gracefully.
func (pp *PrefixProvider) DiscoverModels(ctx context.Context) []ModelInfo {
	if pp.disableDiscover {
		return nil
	}
	pp.mu.RLock()
	if !pp.cachedAt.IsZero() && time.Since(pp.cachedAt) < pp.discoveryTTL {
		out := append([]ModelInfo(nil), pp.cached...)
		pp.mu.RUnlock()
		return out
	}
	pp.mu.RUnlock()

	models := pp.fetchModels(ctx)
	pp.mu.Lock()
	pp.cached = models
	pp.cachedAt = time.Now()
	pp.mu.Unlock()
	return append([]ModelInfo(nil), models...)
}

func (pp *PrefixProvider) fetchModels(ctx context.Context) []ModelInfo {
	discCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	statuses := pp.pool.Status()
	prefix := pp.name + "/"
	for _, st := range statuses {
		req, err := http.NewRequestWithContext(discCtx, http.MethodGet, st.URL+"/v1/models", nil)
		if err != nil {
			continue
		}
		if pp.apiKeyEnv != "" {
			if key := strings.TrimSpace(os.Getenv(pp.apiKeyEnv)); key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
		}
		resp, err := pp.client.Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		var payload struct {
			Data []struct {
				ID      string `json:"id"`
				Created int64  `json:"created"`
				OwnedBy string `json:"owned_by"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &payload) != nil {
			continue
		}
		out := make([]ModelInfo, 0, len(payload.Data))
		for _, item := range payload.Data {
			if item.ID == "" {
				continue
			}
			id := item.ID
			if !strings.HasPrefix(id, prefix) {
				id = prefix + id
			}
			out = append(out, ModelInfo{
				ID:      id,
				Object:  "model",
				Created: item.Created,
				OwnedBy: pp.name,
				Kind:    "openai",
			})
		}
		return out
	}
	return nil
}

// FetchVoices proxies GET /v1/audio/voices from the first responsive upstream in this provider.
func (pp *PrefixProvider) FetchVoices(ctx context.Context) ([]byte, string, int, bool) {
	statuses := pp.pool.Status()
	for _, st := range statuses {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, st.URL+"/v1/audio/voices", nil)
		if err != nil {
			continue
		}
		if pp.apiKeyEnv != "" {
			if key := strings.TrimSpace(os.Getenv(pp.apiKeyEnv)); key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
		}
		resp, err := pp.client.Do(req)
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
