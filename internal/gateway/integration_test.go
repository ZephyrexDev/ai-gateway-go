// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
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

func TestEndToEndDynamicProvidersAudioAndAnonymousAuth(t *testing.T) {
	t.Setenv("INT2_ADMIN", "admin-2")
	t.Setenv("INT2_KEY", "sk-valid-2")

	// 1. Mock Ollama-style 24gb tier supporting /v1/models and /v1/chat/completions.
	var seenChatModel string
	ollama24 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen3.8-27b:q4","created":1000}]}`))
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			seenChatModel, _ = body["model"].(string)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chat-24","choices":[{"message":{"role":"assistant","content":"hi from 24gb"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollama24.Close()

	// 2. Mock OpenAI-compatible Audio backend (speech, transcriptions, translations, voices).
	var seenSpeechModel, seenTranscribeModel, seenTranslateModel string
	var seenAudioBytes []byte
	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"whisper-1"},{"id":"tts-1"}]}`))
		case "/v1/audio/speech":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			seenSpeechModel, _ = body["model"].(string)
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-FAKE-MP3-BYTES"))
		case "/v1/audio/transcriptions":
			_ = r.ParseMultipartForm(1 << 20)
			seenTranscribeModel = r.FormValue("model")
			f, _, err := r.FormFile("file")
			if err == nil {
				seenAudioBytes, _ = io.ReadAll(f)
				_ = f.Close()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"hello world"}`))
		case "/v1/audio/translations":
			_ = r.ParseMultipartForm(1 << 20)
			seenTranslateModel = r.FormValue("model")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"translated hello"}`))
		case "/v1/audio/voices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"voices":["alloy","nova"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer audioSrv.Close()

	cfgJSON := fmt.Sprintf(`{
		"auth": {
			"admin_key_env": "INT2_ADMIN",
			"allow_anonymous": true,
			"virtual_keys": [
				{ "id": "cust-key", "key_env": "INT2_KEY", "client": "acme" }
			]
		},
		"customers": [
			{ "id": "acme", "markup_pct": 20.0 }
		],
		"pricing": {
			"speaches/*": { "audio_request_usd": 0.01 }
		},
		"providers": {
			"24gb": { "upstreams": [%q], "discovery_ttl_sec": 30 },
			"72gb-offline": { "upstreams": ["http://127.0.0.1:1"], "discovery_ttl_sec": 30 },
			"speaches": { "upstreams": [%q], "discovery_ttl_sec": 30 }
		}
	}`, ollama24.URL, audioSrv.URL)

	cfg, err := config.Parse([]byte(cfgJSON), t.TempDir())
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	srv, err := gateway.New(cfg, gateway.AllEnabled())
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}
	defer func() { _ = srv.Close() }()

	gw := httptest.NewServer(srv.Handler)
	defer gw.Close()

	// A. Anonymous GET /v1/models discovers 24gb + speaches while gracefully ignoring offline 72gb tier.
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, gw.URL+"/v1/models", nil)
	resp, err := gw.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	body := string(bodyBytes)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"24gb/qwen3.8-27b:q4"`) || !strings.Contains(body, `"speaches/whisper-1"`) {
		t.Fatalf("dynamic discovery failed: status=%d body=%s", resp.StatusCode, body)
	}

	// B. Anonymous POST /v1/chat/completions routes 24gb/qwen3.8-27b:q4 -> strips prefix to qwen3.8-27b:q4.
	chatReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"24gb/qwen3.8-27b:q4","messages":[{"role":"user","content":"hi"}]}`))
	chatReq.Header.Set("Content-Type", "application/json")
	chatResp, err := gw.Client().Do(chatReq)
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	chatBody, _ := io.ReadAll(chatResp.Body)
	_ = chatResp.Body.Close()
	if chatResp.StatusCode != http.StatusOK || seenChatModel != "qwen3.8-27b:q4" || !strings.Contains(string(chatBody), "hi from 24gb") {
		t.Fatalf("prefix chat failed: status=%d seenModel=%q body=%s", chatResp.StatusCode, seenChatModel, string(chatBody))
	}

	// C. Invalid Bearer token is still strictly rejected (401) even with allow_anonymous=true.
	badReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"24gb/qwen3.8-27b:q4","messages":[]}`))
	badReq.Header.Set("Authorization", "Bearer sk-bogus")
	badResp, err := gw.Client().Do(badReq)
	if err != nil {
		t.Fatalf("bad auth request: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid token, got %d", badResp.StatusCode)
	}

	// D. POST /v1/audio/speech via x-api-key header returns binary audio + billing cost header.
	spReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw.URL+"/v1/audio/speech",
		strings.NewReader(`{"model":"speaches/tts-1","input":"hello","voice":"alloy"}`))
	spReq.Header.Set("Content-Type", "application/json")
	spReq.Header.Set("x-api-key", "sk-valid-2")
	spResp, err := gw.Client().Do(spReq)
	if err != nil {
		t.Fatalf("POST /v1/audio/speech: %v", err)
	}
	spBody, _ := io.ReadAll(spResp.Body)
	_ = spResp.Body.Close()
	if spResp.StatusCode != http.StatusOK || seenSpeechModel != "tts-1" || string(spBody) != "ID3-FAKE-MP3-BYTES" || spResp.Header.Get("X-AI-Gateway-Cost-USD") != "0.012000" {
		t.Fatalf("audio speech failed: status=%d model=%q cost=%q body=%q", spResp.StatusCode, seenSpeechModel, spResp.Header.Get("X-AI-Gateway-Cost-USD"), string(spBody))
	}

	// E. POST /v1/audio/transcriptions (multipart/form-data) strips prefix & preserves binary file bytes.
	buildMultipart := func(modelName string, audio []byte) (*bytes.Buffer, string) {
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		_ = mw.WriteField("model", modelName)
		fw, _ := mw.CreateFormFile("file", "sample.wav")
		_, _ = fw.Write(audio)
		_ = mw.Close()
		return &b, mw.FormDataContentType()
	}
	sampleWAV := []byte{0x52, 0x49, 0x46, 0x46, 0x01, 0x02, 0x03, 0x04}
	mpBuf, mpCT := buildMultipart("speaches/whisper-1", sampleWAV)
	trReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw.URL+"/v1/audio/transcriptions", mpBuf)
	trReq.Header.Set("Content-Type", mpCT)
	trReq.Header.Set("Authorization", "Bearer sk-valid-2")
	trResp, err := gw.Client().Do(trReq)
	if err != nil {
		t.Fatalf("POST /v1/audio/transcriptions: %v", err)
	}
	trBody, _ := io.ReadAll(trResp.Body)
	_ = trResp.Body.Close()
	if trResp.StatusCode != http.StatusOK || seenTranscribeModel != "whisper-1" || !bytes.Equal(seenAudioBytes, sampleWAV) || !strings.Contains(string(trBody), "hello world") {
		t.Fatalf("audio transcriptions failed: status=%d model=%q bytes=%x body=%s", trResp.StatusCode, seenTranscribeModel, seenAudioBytes, string(trBody))
	}

	// F. POST /v1/audio/translations (multipart/form-data).
	mpBuf2, mpCT2 := buildMultipart("speaches/whisper-1", sampleWAV)
	tlReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw.URL+"/v1/audio/translations", mpBuf2)
	tlReq.Header.Set("Content-Type", mpCT2)
	tlResp, err := gw.Client().Do(tlReq)
	if err != nil {
		t.Fatalf("POST /v1/audio/translations: %v", err)
	}
	tlBody, _ := io.ReadAll(tlResp.Body)
	_ = tlResp.Body.Close()
	if tlResp.StatusCode != http.StatusOK || seenTranslateModel != "whisper-1" || !strings.Contains(string(tlBody), "translated hello") {
		t.Fatalf("audio translations failed: status=%d model=%q body=%s", tlResp.StatusCode, seenTranslateModel, string(tlBody))
	}

	// G. GET /v1/audio/voices (both ?provider=speaches and default fallback).
	vReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, gw.URL+"/v1/audio/voices?provider=speaches", nil)
	vResp, err := gw.Client().Do(vReq)
	if err != nil {
		t.Fatalf("GET /v1/audio/voices: %v", err)
	}
	vBody, _ := io.ReadAll(vResp.Body)
	_ = vResp.Body.Close()
	if vResp.StatusCode != http.StatusOK || !strings.Contains(string(vBody), `"alloy"`) {
		t.Fatalf("audio voices failed: status=%d body=%s", vResp.StatusCode, string(vBody))
	}

	// H. GET /v1/audio/voices with ?model= and with no query param (default probe), plus 404 unknown provider.
	vReq2, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, gw.URL+"/v1/audio/voices?model=speaches/tts-1", nil)
	vResp2, err := gw.Client().Do(vReq2)
	if err != nil {
		t.Fatalf("GET /v1/audio/voices?model=: %v", err)
	}
	vBody2, _ := io.ReadAll(vResp2.Body)
	_ = vResp2.Body.Close()
	if vResp2.StatusCode != http.StatusOK || !strings.Contains(string(vBody2), `"nova"`) {
		t.Fatalf("audio voices ?model= failed: status=%d body=%s", vResp2.StatusCode, string(vBody2))
	}
	vReq3, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, gw.URL+"/v1/audio/voices", nil)
	vResp3, err := gw.Client().Do(vReq3)
	if err != nil {
		t.Fatalf("GET /v1/audio/voices fallback: %v", err)
	}
	vBody3, _ := io.ReadAll(vResp3.Body)
	_ = vResp3.Body.Close()
	if vResp3.StatusCode != http.StatusOK || !strings.Contains(string(vBody3), `"alloy"`) {
		t.Fatalf("audio voices default fallback failed: status=%d body=%s", vResp3.StatusCode, string(vBody3))
	}
	vReq4, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, gw.URL+"/v1/audio/voices?provider=nope", nil)
	vResp4, err := gw.Client().Do(vReq4)
	if err != nil {
		t.Fatalf("GET /v1/audio/voices unknown: %v", err)
	}
	_ = vResp4.Body.Close()
	if vResp4.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown voices provider, got %d", vResp4.StatusCode)
	}

	// I. Audio error paths: missing model on speech/transcriptions, non-multipart Content-Type, unknown model.
	badSp, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw.URL+"/v1/audio/speech", strings.NewReader(`{"input":"hi"}`))
	badSp.Header.Set("Content-Type", "application/json")
	badSpResp, _ := gw.Client().Do(badSp)
	_ = badSpResp.Body.Close()
	if badSpResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for speech missing model, got %d", badSpResp.StatusCode)
	}
	badTr, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw.URL+"/v1/audio/transcriptions", strings.NewReader(`{}`))
	badTr.Header.Set("Content-Type", "application/json")
	badTrResp, _ := gw.Client().Do(badTr)
	_ = badTrResp.Body.Close()
	if badTrResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-multipart transcription, got %d", badTrResp.StatusCode)
	}
	// Unknown model on speech & transcription -> 404.
	unkSp, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw.URL+"/v1/audio/speech", strings.NewReader(`{"model":"nope/tts","input":"hi"}`))
	unkSp.Header.Set("Content-Type", "application/json")
	unkSpResp, _ := gw.Client().Do(unkSp)
	_ = unkSpResp.Body.Close()
	if unkSpResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown speech model, got %d", unkSpResp.StatusCode)
	}
	mpBuf3, mpCT3 := buildMultipart("nope/whisper", sampleWAV)
	unkTr, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw.URL+"/v1/audio/transcriptions", mpBuf3)
	unkTr.Header.Set("Content-Type", mpCT3)
	unkTrResp, _ := gw.Client().Do(unkTr)
	_ = unkTrResp.Body.Close()
	if unkTrResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown transcription model, got %d", unkTrResp.StatusCode)
	}

	// J. Health & /admin/pools include dynamic providers.
	hReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, gw.URL+"/health", nil)
	hResp, _ := gw.Client().Do(hReq)
	hBody, _ := io.ReadAll(hResp.Body)
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK || !strings.Contains(string(hBody), `"speaches"`) {
		t.Fatalf("health missing providers: %s", string(hBody))
	}
	pReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, gw.URL+"/admin/pools", nil)
	pReq.Header.Set("Authorization", "Bearer admin-2")
	pResp, _ := gw.Client().Do(pReq)
	pBody, _ := io.ReadAll(pResp.Body)
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusOK || !strings.Contains(string(pBody), `"provider:speaches"`) {
		t.Fatalf("/admin/pools missing provider:speaches: %s", string(pBody))
	}
}
