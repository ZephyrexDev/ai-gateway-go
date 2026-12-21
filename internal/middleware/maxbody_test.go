// SPDX-License-Identifier: AGPL-3.0-or-later

package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMaxBody(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		limit    int64
		body     string
		wantRead int
		wantBig  bool
	}{
		{"under the limit", 16, "0123456789", 10, false},
		{"exactly the limit", 10, "0123456789", 10, false},
		{"over the limit", 8, "0123456789", 8, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var n int
			var readErr error
			h := MaxBody(tc.limit)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				var b []byte
				b, readErr = io.ReadAll(r.Body)
				n = len(b)
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(tc.body))
			h.ServeHTTP(httptest.NewRecorder(), req)
			if n != tc.wantRead {
				t.Fatalf("read %d bytes, want %d", n, tc.wantRead)
			}
			if got := IsBodyTooLarge(readErr); got != tc.wantBig {
				t.Fatalf("IsBodyTooLarge = %v (err %v), want %v", got, readErr, tc.wantBig)
			}
		})
	}
}

func TestMaxBodyDefaultLimit(t *testing.T) {
	t.Parallel()
	var readErr error
	h := MaxBody(0)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, readErr = io.Copy(io.Discard, r.Body)
	}))
	over := io.LimitReader(zeroReader{}, DefaultMaxBodyBytes+1)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", over)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !IsBodyTooLarge(readErr) {
		t.Fatalf("a body one byte over the default limit read without error: %v", readErr)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
