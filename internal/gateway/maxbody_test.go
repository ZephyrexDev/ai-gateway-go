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
	"sync/atomic"
	"testing"
)

func TestOversizedBodyGets413(t *testing.T) {
	t.Setenv("MAXBODY_USER_KEY", "user-tok")

	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","choices":[]}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	raw, _ := json.Marshal(map[string]any{
		"server": map[string]any{"max_body_mb": 1},
		"auth": map[string]any{
			"virtual_keys": []map[string]any{
				{"id": "u", "key_env": "MAXBODY_USER_KEY", "client": "acme"},
			},
		},
		"usage":  map[string]any{"log_path": filepath.Join(dir, "usage.jsonl")},
		"models": map[string]any{"m": map[string]any{"kind": "openai", "upstream": upstream.URL}},
	})
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	rel, err := NewReloadable(cfgPath, AllEnabled())
	if err != nil {
		t.Fatalf("NewReloadable: %v", err)
	}
	defer func() { _ = rel.Close() }()

	post := func(body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer user-tok")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rel.ServeHTTP(rec, req)
		return rec
	}

	small := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if rec := post(small); rec.Code != http.StatusOK {
		t.Fatalf("small body: %d %s", rec.Code, rec.Body.String())
	}

	pad := strings.Repeat("x", 2<<20) // 2 MiB, over the 1 MiB limit
	big := []byte(`{"model":"m","messages":[{"role":"user","content":"` + pad + `"}]}`)
	before := hits.Load()
	rec := post(big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("2 MiB body: got %d, want 413", rec.Code)
	}
	if hits.Load() != before {
		t.Fatalf("an oversized body reached the upstream")
	}
}
