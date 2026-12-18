// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/gateway"
)

// startFakeMCPServer starts a real Streamable HTTP MCP JSON-RPC 2.0 server on loopback.
func startFakeMCPServer(t *testing.T, tag string, tools []map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": tools},
			})
		case "tools/call":
			out, _ := json.Marshal([]map[string]any{{"site": tag, "tool": req.Params["name"], "args": req.Params["arguments"]}})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": string(out)}}},
			})
		}
	}))
}

func TestEndToEndIntegrationBillingAnthropicFallbackAndMCP(t *testing.T) {
	t.Setenv("INT_ADMIN_KEY", "int-admin")
	t.Setenv("INT_GLOBEX_KEY", "int-globex-secret")

	// 1. Real loopback upstream servers: failing primary + healthy fallback (sync + SSE).
	primaryDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer primaryDown.Close()

	fallbackLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":500,\"total_tokens\":1500}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-1","model":"qwen-backup","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Hello from fallback"}}],"usage":{"prompt_tokens":10000,"completion_tokens":5000,"total_tokens":15000}}`))
	}))
	defer fallbackLLM.Close()

	// 2. Real loopback Streamable HTTP MCP upstreams.
	opnHouse := startFakeMCPServer(t, "house", []map[string]any{
		{"name": "get_interfaces", "description": "Interfaces", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
	})
	defer opnHouse.Close()
	opnGlobex := startFakeMCPServer(t, "globex", []map[string]any{
		{"name": "get_interfaces", "description": "Interfaces", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
	})
	defer opnGlobex.Close()

	// 3. Write full config with pricing, customer 25% markup, hard monthly budget ($0.05),
	//    model alias, cross-model fallback chain, and durable JSONL ledger.
	dir := t.TempDir()
	ledgerPath := filepath.Join(dir, "usage.jsonl")
	cfgPath := filepath.Join(dir, "config.json")
	cfgRaw, _ := json.Marshal(map[string]any{
		"auth": map[string]any{
			"admin_key_env": "INT_ADMIN_KEY",
			"virtual_keys": []map[string]any{
				{
					"id":                  "globex-prod",
					"key_env":             "INT_GLOBEX_KEY",
					"client":              "globex",
					"team":                "platform",
					"allowed_mcp_targets": []string{"globex", "globex.*"},
				},
			},
		},
		"usage": map[string]any{"log_path": ledgerPath},
		"customers": []map[string]any{
			{
				"id":                 "globex",
				"name":               "Globex Corp",
				"markup_pct":         25.0,
				"monthly_budget_usd": 0.05,
				"soft_budget_pct":    50.0,
				"hard_cap":           true,
			},
		},
		"pricing": map[string]any{
			"qwen-*":   map[string]any{"input_per_1m_usd": 2.0, "output_per_1m_usd": 4.0},
			"opnsense": map[string]any{"mcp_call_usd": 0.002},
		},
		"model_aliases":   map[string]string{"smart": "qwen-primary"},
		"fallback_models": map[string][]string{"qwen-primary": {"qwen-backup"}},
		"models": map[string]any{
			"qwen-primary": map[string]any{"kind": "openai", "upstream": primaryDown.URL},
			"qwen-backup":  map[string]any{"kind": "openai", "upstream": fallbackLLM.URL},
		},
		"mcp": map[string]any{
			"services": map[string]any{
				"opnsense": map[string]any{
					"default_client": "zephyrex",
					"toon":           true,
					"clients": map[string]any{
						"zephyrex": map[string]any{"primary": "house", "sites": map[string]any{"house": map[string]any{"url": opnHouse.URL}}},
						"globex":      map[string]any{"url": opnGlobex.URL},
					},
				},
			},
		},
	})
	if err := os.WriteFile(cfgPath, cfgRaw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	rel, err := gateway.NewReloadable(cfgPath, gateway.AllEnabled())
	if err != nil {
		t.Fatalf("NewReloadable: %v", err)
	}
	gw := httptest.NewServer(rel)
	defer func() {
		gw.Close()
		_ = rel.Close()
	}()

	doReq := func(method, path, token string, body string) (int, http.Header, string) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, gw.URL+path, rdr)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := gw.Client().Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header, string(data)
	}

	// A. Anthropic /v1/messages using alias "smart" -> fails over from qwen-primary (503) to qwen-backup (200)!
	//    Tokens: 10k in ($0.02) + 5k out ($0.02) = $0.04 cost -> $0.05 billable (25% markup) -> hits $0.05 monthly cap!
	status, hdr, body := doReq(http.MethodPost, "/v1/messages", "int-globex-secret",
		`{"model":"smart","max_tokens":100,"messages":[{"role":"user","content":"Hello"}]}`)
	if status != http.StatusOK || !strings.Contains(body, "Hello from fallback") || !strings.Contains(body, `"input_tokens":10000`) {
		t.Fatalf("anthropic failover failed: status=%d body=%s", status, body)
	}
	if hdr.Get("X-AI-Gateway-Cost-USD") != "0.050000" {
		t.Fatalf("expected X-AI-Gateway-Cost-USD=0.050000, got %q", hdr.Get("X-AI-Gateway-Cost-USD"))
	}

	// B. Next request from globex hits the hard monthly customer budget cap ($0.05) -> 402 Payment Required!
	status, _, body = doReq(http.MethodPost, "/v1/chat/completions", "int-globex-secret",
		`{"model":"qwen-backup","messages":[{"role":"user","content":"Should be blocked"}]}`)
	if status != http.StatusPaymentRequired {
		t.Fatalf("expected 402 on exceeded customer budget, got %d body=%s", status, body)
	}

	// C. Admin billing summary + CSV export report exact cost ($0.04), billable ($0.05), margin ($0.01).
	status, _, body = doReq(http.MethodGet, "/admin/billing/summary?client=globex", "int-admin", "")
	if status != http.StatusOK || !strings.Contains(body, `"total_cost_usd":0.04`) || !strings.Contains(body, `"total_billable_usd":0.05`) || !strings.Contains(body, `"total_margin_usd":0.01`) {
		t.Fatalf("billing summary mismatch: status=%d body=%s", status, body)
	}
	status, _, csvBody := doReq(http.MethodGet, "/admin/billing/export.csv?client=globex", "int-admin", "")
	if status != http.StatusOK || !strings.Contains(csvBody, "globex,globex-prod,platform,chat,qwen-backup") {
		t.Fatalf("billing csv mismatch: status=%d body=%s", status, csvBody)
	}

	// D. Restart simulation: reload from disk (replays JSONL ledger) -> globex is STILL capped at 402!
	status, _, _ = doReq(http.MethodPost, "/admin/reload", "int-admin", "")
	if status != http.StatusOK {
		t.Fatalf("reload failed: %d", status)
	}
	status, _, _ = doReq(http.MethodPost, "/v1/chat/completions", "int-globex-secret", `{"model":"qwen-backup","messages":[]}`)
	if status != http.StatusPaymentRequired {
		t.Fatalf("expected 402 to persist after reload/replay, got %d", status)
	}

	// E. Real Streamable HTTP MCP round-trip with a fresh unscoped admin-created key over loopback TCP.
	_, _, _ = doReq(http.MethodPost, "/admin/keys", "int-admin",
		`{"id":"zeph-key","client":"zephyrex","secret":"zeph-tok","allowed_mcp_targets":["zephyrex","zephyrex.*"]}`)
	status, _, mcpBody := doReq(http.MethodPost, "/opnsense/mcp", "zeph-tok",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_interfaces","arguments":{}}}`)
	if status != http.StatusOK || !strings.Contains(mcpBody, "house") {
		t.Fatalf("real MCP call failed: status=%d body=%s", status, mcpBody)
	}
	// Zephyrex key is blocked from calling globex target.
	status, _, mcpBody = doReq(http.MethodPost, "/opnsense/mcp", "zeph-tok",
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_interfaces","arguments":{"target":"globex"}}}`)
	if status != http.StatusOK || !strings.Contains(mcpBody, `"isError":true`) || !strings.Contains(mcpBody, "forbidden") {
		t.Fatalf("expected MCP target ACL block, got status=%d body=%s", status, mcpBody)
	}

	// F. SSE streaming chat call tracks streaming usage tokens.
	status, _, sseBody := doReq(http.MethodPost, "/v1/chat/completions", "zeph-tok",
		`{"model":"qwen-backup","stream":true,"messages":[{"role":"user","content":"stream"}]}`)
	if status != http.StatusOK || !bytes.Contains([]byte(sseBody), []byte("data: [DONE]")) {
		t.Fatalf("SSE stream failed: status=%d body=%s", status, sseBody)
	}
	status, _, usageBody := doReq(http.MethodGet, "/admin/usage?key_id=zeph-key", "int-admin", "")
	if status != http.StatusOK || !strings.Contains(usageBody, `"total_tokens":1500`) {
		t.Fatalf("expected 1500 streamed tokens for zeph-key, got status=%d body=%s", status, usageBody)
	}
}
