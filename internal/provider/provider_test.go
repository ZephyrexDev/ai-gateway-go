// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
	"github.com/ZephyrexDev/ai-gateway-go/internal/pool"
	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

func TestSystemOneDecisionViaChatAndNative(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"/local/d1.gguf","answers":{"ok":true}}`))
	}))
	defer upstream.Close()

	so, err := NewSystemOne("liquid-d1", config.ModelConfig{
		Kind: "decision",
		Spec: pool.Spec{Upstream: upstream.URL},
	}, upstream.Client(), nil)
	if err != nil {
		t.Fatalf("NewSystemOne: %v", err)
	}

	chatBody := []byte(`{"model":"liquid-d1","messages":[{"role":"system","content":"context"},{"role":"user","content":"{\"questions\":{\"ok\":{\"type\":\"noul\"}}}"}]}`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader(chatBody))
	so.HandleChat(rec, req, chatBody)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"liquid-d1"`) {
		t.Fatalf("chat resp: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSystemOneEmbeddingsSendsTheBareModelUpstream(t *testing.T) {
	cases := []struct{ name, configured, want string }{
		{"3-5gb/nomic-embed-text-v1.5", "", "nomic-embed-text-v1.5"},
		{"3-5gb/nomic-embed-text-v1.5", "nomic-v1.5-q8", "nomic-v1.5-q8"},
		{"nomic", "", "nomic"},
	}
	for _, tc := range cases {
		var got string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			got, _ = body["model"].(string)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"embedding":[0.1]}],"model":"x"}`))
		}))
		so, err := NewSystemOne(tc.name, config.ModelConfig{
			Kind:          "embeddings",
			UpstreamModel: tc.configured,
			Spec:          pool.Spec{Upstream: upstream.URL},
		}, upstream.Client(), nil)
		if err != nil {
			t.Fatalf("NewSystemOne: %v", err)
		}
		body := []byte(`{"model":"` + tc.name + `","input":"hello"}`)
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embeddings", bytes.NewReader(body))
		so.HandleEmbeddings(rec, req, body)
		upstream.Close()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: code=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
		if got != tc.want {
			t.Errorf("%s: upstream model = %q, want %q", tc.name, got, tc.want)
		}
		if !strings.Contains(rec.Body.String(), `"model":"`+tc.name+`"`) {
			t.Errorf("%s: response model not the gateway name: %s", tc.name, rec.Body.String())
		}
	}
}

func TestComfyUIImageGeneration(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/prompt":
			_, _ = w.Write([]byte(`{"prompt_id":"p1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/history/p1":
			_, _ = w.Write([]byte(`{"p1":{"outputs":{"9":{"images":[{"filename":"out.png","subfolder":"","type":"output"}]}}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/view":
			_, _ = w.Write([]byte("PNGDATA"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	dir := t.TempDir()
	wfDir := filepath.Join(dir, "workflows")
	_ = os.MkdirAll(wfDir, 0o755)
	_ = os.WriteFile(filepath.Join(wfDir, "sdxl.json"), []byte(`{"6":{"inputs":{"text":""}},"3":{"inputs":{"seed":0}}}`), 0o644)

	c, err := NewComfyUI("sdxl", config.ModelConfig{
		Kind:       "comfyui",
		ComfyUIURL: upstream.URL,
		Workflow:   "sdxl.json",
		Bindings:   map[string][]string{"positive": {"6", "text"}, "seed": {"3", "seed"}},
	}, dir, "workflows", upstream.Client(), nil)
	if err != nil {
		t.Fatalf("NewComfyUI: %v", err)
	}

	body := []byte(`{"model":"sdxl","prompt":"a cat","size":"512x512"}`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/images/generations", bytes.NewReader(body))
	c.HandleImages(rec, req, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("comfy resp: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Data) != 1 || out.Data[0].B64 == "" {
		t.Fatalf("unexpected image response: %s", rec.Body.String())
	}
}

func TestOpenAICompatFailoverAndUsageTracking(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer primary.Close()

	var seenModel string
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`))
	}))
	defer fallback.Close()

	tr, _ := usage.NewTracker("", nil, nil)
	p, err := NewOpenAICompat("qwen-72gb", config.ModelConfig{
		Kind: "openai",
		Spec: pool.Spec{
			Tiers: []pool.TierConfig{
				{Targets: []pool.UpstreamTarget{{URL: primary.URL, Model: "qwen3.8:q8"}}},
				{Targets: []pool.UpstreamTarget{{URL: fallback.URL, Model: "qwen3.8-vllm"}}},
			},
		},
	}, primary.Client(), tr)
	if err != nil {
		t.Fatalf("NewOpenAICompat: %v", err)
	}

	reqBody := []byte(`{"model":"qwen-72gb","messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	p.HandleChat(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody)), reqBody)
	if rec.Code != http.StatusOK || seenModel != "qwen3.8-vllm" {
		t.Fatalf("failover failed: code=%d seenModel=%q body=%s", rec.Code, seenModel, rec.Body.String())
	}
	if tr.Snapshot("", "", "").Total.TotalTokens != 20 {
		t.Fatalf("expected 20 tracked tokens, got %+v", tr.Snapshot("", "", "").Total)
	}
}
