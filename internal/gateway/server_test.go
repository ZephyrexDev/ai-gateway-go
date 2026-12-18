// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
)

func TestGatewayAuthACLsAdminUsageAndHotReload(t *testing.T) {
	t.Setenv("TEST_ADMIN_KEY", "admin-tok")
	t.Setenv("TEST_USER_KEY", "user-tok")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	writeCfg := func(extraModel string) {
		models := map[string]any{
			"qwen-local": map[string]any{"kind": "openai", "upstream": upstream.URL},
			"restricted": map[string]any{"kind": "openai", "upstream": upstream.URL},
		}
		if extraModel != "" {
			models[extraModel] = map[string]any{"kind": "openai", "upstream": upstream.URL}
		}
		raw, _ := json.Marshal(map[string]any{
			"auth": map[string]any{
				"admin_key_env": "TEST_ADMIN_KEY",
				"virtual_keys": []map[string]any{
					{
						"id":             "openwebui",
						"key_env":        "TEST_USER_KEY",
						"client":         "zephyrex",
						"allowed_models": []string{"qwen-*"},
					},
				},
			},
			"usage":  map[string]any{"log_path": filepath.Join(dir, "usage.jsonl")},
			"models": models,
			"mcp": map[string]any{
				"services": map[string]any{
					"netbox": map[string]any{"url": "http://127.0.0.1:2/mcp"},
				},
			},
		})
		_ = os.WriteFile(cfgPath, raw, 0o600)
	}
	writeCfg("")

	rel, err := NewReloadable(cfgPath, AllEnabled())
	if err != nil {
		t.Fatalf("NewReloadable: %v", err)
	}
	defer func() { _ = rel.Close() }()

	// /health bypasses auth.
	rec := httptest.NewRecorder()
	rel.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("health: %d", rec.Code)
	}

	// Unauthenticated /v1/models -> 401.
	rec = httptest.NewRecorder()
	rel.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// Scoped key sees only allowed models on /v1/models and gets 403 on restricted model.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer user-tok")
	rec = httptest.NewRecorder()
	rel.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"qwen-local"`) || strings.Contains(rec.Body.String(), `"restricted"`) {
		t.Fatalf("scoped models: code=%d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{"model":"restricted","messages":[]}`)))
	req.Header.Set("Authorization", "Bearer user-tok")
	rec = httptest.NewRecorder()
	rel.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on restricted model, got %d", rec.Code)
	}

	// Allowed chat call succeeds and records 15 tokens under key "openwebui".
	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{"model":"qwen-local","messages":[]}`)))
	req.Header.Set("Authorization", "Bearer user-tok")
	rec = httptest.NewRecorder()
	rel.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
	}

	// Admin /admin/usage requires admin key and reports 15 tokens for openwebui.
	rec = httptest.NewRecorder()
	rel.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/usage", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on admin without key, got %d", rec.Code)
	}
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/usage?key_id=openwebui", nil)
	req.Header.Set("Authorization", "Bearer admin-tok")
	rec = httptest.NewRecorder()
	rel.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total_tokens":15`) {
		t.Fatalf("admin usage: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Prometheus /metrics exposes counters and pool gauges.
	rec = httptest.NewRecorder()
	rel.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ai_gateway_pool_in_flight") {
		t.Fatalf("metrics: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Hot reload adds a new model cleanly via POST /admin/reload.
	writeCfg("qwen-72gb")
	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/admin/reload", nil)
	req.Header.Set("Authorization", "Bearer admin-tok")
	rec = httptest.NewRecorder()
	rel.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("reload: code=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer user-tok")
	rec = httptest.NewRecorder()
	rel.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"qwen-72gb"`) {
		t.Fatalf("expected qwen-72gb after reload, got %s", rec.Body.String())
	}

	// Verify config.Parse still works for minimal config.
	if _, err := config.Parse([]byte(`{"models":{"m":{"kind":"openai","upstream":"http://127.0.0.1:1"}}}`), dir); err != nil {
		t.Fatalf("minimal parse: %v", err)
	}
}
