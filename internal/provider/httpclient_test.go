// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/config"
	"github.com/JamesonRGrieve/ai-gateway-go/internal/pool"
)

// newCompatOver builds an OpenAICompat over one upstream with the provider's
// own default client (nil), so the real timeout behaviour is under test.
func newCompatOver(t *testing.T, url string, timeoutSec float64) *OpenAICompat {
	t.Helper()
	p, err := NewOpenAICompat("m", config.ModelConfig{
		Kind:       "openai",
		TimeoutSec: timeoutSec,
		Spec: pool.Spec{Tiers: []pool.TierConfig{
			{Targets: []pool.UpstreamTarget{{URL: url, Model: "up"}}},
		}},
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewOpenAICompat: %v", err)
	}
	return p
}

func TestStreamOutlivesUpstreamTimeout(t *testing.T) {
	t.Parallel()
	const chunks = 6
	// Headers at once, then one SSE chunk every 100ms: 600ms in all, three
	// times the 200ms timeout, which must bound only the wait for headers.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for i := range chunks {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			_, _ = fmt.Fprintf(w, "data: {\"chunk\":%d}\n\n", i)
			if fl != nil {
				fl.Flush()
			}
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	p := newCompatOver(t, upstream.URL, 0.2)
	body := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	p.HandleChat(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)), body)

	got := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, body %q", rec.Code, got)
	}
	if !strings.Contains(got, fmt.Sprintf(`{"chunk":%d}`, chunks-1)) || !strings.Contains(got, "[DONE]") {
		t.Fatalf("stream was cut short: %q", got)
	}
}

func TestUpstreamHeaderTimeoutStillFailsFast(t *testing.T) {
	t.Parallel()
	// No headers for 2s: the 100ms timeout must fail the call long before that.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()

	p := newCompatOver(t, upstream.URL, 0.1)
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	start := time.Now()
	p.HandleChat(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)), body)

	if rec.Code == http.StatusOK {
		t.Fatalf("a silent upstream answered 200: %q", rec.Body.String())
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("header timeout took %v, want well under 1s", took)
	}
}

func TestUpstreamTimeout(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		sec  float64
		want time.Duration
	}{
		{"unset uses default", 0, defaultUpstreamTimeout},
		{"negative uses default", -1, defaultUpstreamTimeout},
		{"fractional seconds", 1.5, 1500 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := upstreamTimeout(tc.sec, defaultUpstreamTimeout); got != tc.want {
				t.Fatalf("upstreamTimeout(%v) = %v, want %v", tc.sec, got, tc.want)
			}
		})
	}
}

func TestStreamingClientHasNoWholeRequestTimeout(t *testing.T) {
	t.Parallel()
	c := newStreamingClient(3 * time.Second)
	if c.Timeout != 0 {
		t.Fatalf("Client.Timeout = %v, want 0 (it would cut streams)", c.Timeout)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout != 3*time.Second {
		t.Fatalf("transport = %#v, want ResponseHeaderTimeout 3s", c.Transport)
	}
}
