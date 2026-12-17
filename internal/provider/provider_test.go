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

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/pool"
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
	}, upstream.Client())
	if err != nil {
		t.Fatalf("NewSystemOne: %v", err)
	}

	chatBody := []byte(`{"model":"liquid-d1","messages":[{"role":"system","content":"context"},{"role":"user","content":"{\"questions\":{\"ok\":{\"type\":\"noul\"}}}"}]}`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(chatBody))
	so.HandleChat(rec, req, chatBody)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"liquid-d1"`) {
		t.Fatalf("chat resp: code=%d body=%s", rec.Code, rec.Body.String())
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
	}, dir, "workflows", upstream.Client())
	if err != nil {
		t.Fatalf("NewComfyUI: %v", err)
	}

	body := []byte(`{"model":"sdxl","prompt":"a cat","size":"512x512"}`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(body))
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
