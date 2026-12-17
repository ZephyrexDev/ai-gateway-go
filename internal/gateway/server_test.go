// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
)

func TestGatewayHealthModelsAndAuthMiddleware(t *testing.T) {
	t.Setenv("TEST_GW_KEY", "secret-key")
	raw := `{
		"auth": {"virtual_keys_env": ["TEST_GW_KEY"]},
		"models": {
			"qwen-local": {"kind": "openai", "upstream": "http://127.0.0.1:1"}
		},
		"mcp": {
			"services": {
				"netbox": {"url": "http://127.0.0.1:2/mcp"}
			}
		}
	}`
	cfg, err := config.Parse([]byte(raw), t.TempDir())
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	srv, err := New(cfg, AllEnabled())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// /health bypasses virtual key auth.
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"netbox"`) {
		t.Fatalf("health: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// /v1/models rejects unauthenticated requests when virtual keys are configured.
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// Authorized /v1/models succeeds and sets X-Request-ID.
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer secret-key")
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"qwen-local"`) || rec.Header().Get("X-Request-ID") == "" {
		t.Fatalf("models: code=%d hdr=%s body=%s", rec.Code, rec.Header().Get("X-Request-ID"), rec.Body.String())
	}

	// MCP initialize handshake on /mcp succeeds with auth.
	initBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(initBody))
	req.Header.Set("Authorization", "Bearer secret-key")
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ai-gateway-go"`) {
		t.Fatalf("mcp init: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
