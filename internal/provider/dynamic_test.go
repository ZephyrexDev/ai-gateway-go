// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/pool"
)

func TestPrefixProviderDiscoveryAndCaching(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			hits.Add(1)
			WriteJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "qwen3.8-27b:q4", "created": 100},
					{"id": "24gb/already-prefixed", "created": 101},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	pp, err := NewPrefixProvider("24gb", config.ProviderConfig{
		Spec:            pool.Spec{Upstreams: []string{upstream.URL}},
		DiscoveryTTLSec: 60,
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewPrefixProvider: %v", err)
	}

	models := pp.DiscoverModels(context.Background())
	if len(models) != 2 {
		t.Fatalf("expected 2 discovered models, got %+v", models)
	}
	if models[0].ID != "24gb/qwen3.8-27b:q4" || models[1].ID != "24gb/already-prefixed" {
		t.Fatalf("unexpected discovered model IDs: %+v", models)
	}

	// Second call within TTL must hit cache (hits stays 1).
	_ = pp.DiscoverModels(context.Background())
	if hits.Load() != 1 {
		t.Fatalf("expected cached discovery (1 upstream hit), got %d", hits.Load())
	}

	// Unreachable provider returns nil gracefully without error.
	dead, err := NewPrefixProvider("72gb-vllm", config.ProviderConfig{
		Spec: pool.Spec{Upstreams: []string{"http://127.0.0.1:1"}},
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewPrefixProvider dead: %v", err)
	}
	if got := dead.DiscoverModels(context.Background()); len(got) != 0 {
		t.Fatalf("expected empty models for unreachable provider, got %+v", got)
	}
}

func TestRewriteMultipartModelPreservesBinary(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "speaches/whisper-1")
	_ = mw.WriteField("language", "en")
	fw, err := mw.CreateFormFile("file", "clip.wav")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	binaryPayload := []byte{0x52, 0x49, 0x46, 0x46, 0x00, 0xff, 0x01, 0x02}
	_, _ = fw.Write(binaryPayload)
	_ = mw.Close()

	rewritten, newCT, err := rewriteMultipartModel(buf.Bytes(), mw.FormDataContentType(), "whisper-1")
	if err != nil {
		t.Fatalf("rewriteMultipartModel: %v", err)
	}
	_, params, err := mime.ParseMediaType(newCT)
	if err != nil {
		t.Fatalf("ParseMediaType: %v", err)
	}
	mr := multipart.NewReader(bytes.NewReader(rewritten), params["boundary"])
	fields := map[string]string{}
	var gotFile []byte
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			t.Fatalf("NextPart: %v", perr)
		}
		data, _ := io.ReadAll(part)
		_ = part.Close()
		if part.FormName() == "file" {
			gotFile = data
		} else {
			fields[part.FormName()] = string(data)
		}
	}
	if fields["model"] != "whisper-1" || fields["language"] != "en" {
		t.Fatalf("unexpected rewritten fields: %+v", fields)
	}
	if !bytes.Equal(gotFile, binaryPayload) {
		t.Fatalf("binary file payload corrupted: got %x want %x", gotFile, binaryPayload)
	}
}

func TestPrefixProviderStripPrefixToggle(t *testing.T) {
	t.Parallel()
	var seenModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenModel, _ = body["model"].(string)
		WriteJSON(w, http.StatusOK, map[string]any{"id": "ok", "choices": []any{}})
	}))
	defer upstream.Close()

	keep := false
	pp, err := NewPrefixProvider("custom", config.ProviderConfig{
		Spec:        pool.Spec{Upstreams: []string{upstream.URL}},
		StripPrefix: &keep,
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewPrefixProvider: %v", err)
	}
	p := pp.ForModel("custom/foo-1", "foo-1")
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/chat/completions", nil)
	p.HandleChat(rec, req, []byte(`{"model":"custom/foo-1","messages":[]}`))
	if rec.Code != http.StatusOK || seenModel != "custom/foo-1" {
		t.Fatalf("expected preserved prefix custom/foo-1, got status=%d model=%q", rec.Code, seenModel)
	}
}

func TestAudioMultipartFailoverAcrossPool(t *testing.T) {
	t.Parallel()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failing.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]any{"text": "recovered"})
	}))
	defer healthy.Close()

	o, err := NewOpenAICompat("whisper-pool", config.ModelConfig{
		Kind: "audio",
		Spec: pool.Spec{
			Upstreams: []string{failing.URL, healthy.URL},
		},
		UpstreamModel: "whisper-large",
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewOpenAICompat: %v", err)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "whisper-pool")
	fw, _ := mw.CreateFormFile("file", "a.wav")
	_, _ = fw.Write([]byte("RIFF"))
	_ = mw.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/audio/transcriptions", nil)
	o.HandleAudioMultipart(rec, req, "audio_transcription", "/v1/audio/transcriptions", buf.Bytes(), mw.FormDataContentType())
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("recovered")) {
		t.Fatalf("expected multipart failover to healthy tier, got status=%d body=%s", rec.Code, rec.Body.String())
	}
}
