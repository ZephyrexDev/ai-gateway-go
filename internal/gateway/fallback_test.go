// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFallbackWriterHoldsFailure(t *testing.T) {
	t.Parallel()
	dst := httptest.NewRecorder()
	fw := newFallbackWriter(dst)
	fw.Header().Set("Content-Type", "application/json")
	fw.WriteHeader(http.StatusServiceUnavailable)
	_, _ = fw.Write([]byte(`{"error":"busy"}`))

	if !fw.failed() {
		t.Fatal("a 503 attempt should count as failed")
	}
	if dst.Body.Len() != 0 || dst.Header().Get("Content-Type") != "" {
		t.Fatalf("a failed attempt reached the client: %q %v", dst.Body.String(), dst.Header())
	}

	fw.replay()
	if dst.Code != http.StatusServiceUnavailable || dst.Body.String() != `{"error":"busy"}` ||
		dst.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("replay = %d %q %v", dst.Code, dst.Body.String(), dst.Header())
	}
}

func TestFallbackWriterStreamsSuccess(t *testing.T) {
	t.Parallel()
	dst := httptest.NewRecorder()
	fw := newFallbackWriter(dst)
	fw.Header().Set("Content-Type", "text/event-stream")
	fw.WriteHeader(http.StatusOK)
	_, _ = fw.Write([]byte("data: {\"chunk\":0}\n\n"))

	// Committed on the status line: the chunk is already the client's, before
	// the attempt ends, and Flush passes through.
	if fw.failed() || dst.Code != http.StatusOK || dst.Body.String() != "data: {\"chunk\":0}\n\n" {
		t.Fatalf("not streamed through: failed=%v code=%d body=%q", fw.failed(), dst.Code, dst.Body.String())
	}
	if dst.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("headers not committed: %v", dst.Header())
	}
	fw.Flush()
	if !dst.Flushed {
		t.Fatal("Flush did not reach the client")
	}
}

func TestFallbackWriterImplicitOKAndClientErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		status     int // 0: Write without WriteHeader
		wantFailed bool
	}{
		{"implicit 200", 0, false},
		{"404 is final", http.StatusNotFound, false},
		{"429 is final", http.StatusTooManyRequests, false},
		{"502 falls through", http.StatusBadGateway, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dst := httptest.NewRecorder()
			fw := newFallbackWriter(dst)
			if tc.status != 0 {
				fw.WriteHeader(tc.status)
			}
			_, _ = fw.Write([]byte("x"))
			if fw.failed() != tc.wantFailed {
				t.Fatalf("failed() = %v, want %v", fw.failed(), tc.wantFailed)
			}
			if sent := dst.Body.Len() > 0; sent == tc.wantFailed {
				t.Fatalf("body sent = %v for status %d", sent, tc.status)
			}
		})
	}
}

func TestFallbackWriterNothingWritten(t *testing.T) {
	t.Parallel()
	// A candidate that writes nothing (its client hung up) is not a failure:
	// the chain must stop rather than try the next model.
	fw := newFallbackWriter(httptest.NewRecorder())
	if fw.failed() {
		t.Fatal("an attempt that wrote nothing counted as failed")
	}
}
