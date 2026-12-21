// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

import (
	"bytes"
	"fmt"
	"net/http"
)

// fallbackWriter lets a fallback chain try one candidate model after another
// without buffering a good answer.
//
// The first status a candidate writes decides it. Below 500 the writer
// commits: headers and status go to the client at once, and every later
// Write and Flush passes straight through, so a streamed completion streams.
// At 500 or above nothing reaches the client: the body is held so the chain
// can try the next candidate, and replay sends it if no candidate succeeds.
type fallbackWriter struct {
	dst       http.ResponseWriter
	header    http.Header
	status    int
	committed bool
	buf       bytes.Buffer
}

func newFallbackWriter(dst http.ResponseWriter) *fallbackWriter {
	return &fallbackWriter{dst: dst, header: make(http.Header)}
}

func (f *fallbackWriter) Header() http.Header {
	if f.committed {
		return f.dst.Header()
	}
	return f.header
}

func (f *fallbackWriter) WriteHeader(code int) {
	if f.status != 0 {
		return
	}
	f.status = code
	if code >= http.StatusInternalServerError {
		return
	}
	copyHeader(f.dst.Header(), f.header)
	f.dst.WriteHeader(code)
	f.committed = true
}

func (f *fallbackWriter) Write(p []byte) (int, error) {
	if f.status == 0 {
		f.WriteHeader(http.StatusOK)
	}
	if f.committed {
		n, err := f.dst.Write(p)
		if err != nil {
			return n, fmt.Errorf("write response: %w", err)
		}
		return n, nil
	}
	n, _ := f.buf.Write(p) // bytes.Buffer.Write never returns an error
	return n, nil
}

// Flush passes through once committed, so SSE chunks reach the client as
// they arrive.
func (f *fallbackWriter) Flush() {
	if !f.committed {
		return
	}
	if fl, ok := f.dst.(http.Flusher); ok {
		fl.Flush()
	}
}

// failed reports whether the candidate answered 5xx (nothing sent yet).
func (f *fallbackWriter) failed() bool {
	return f.status >= http.StatusInternalServerError
}

// replay sends a held failure to the client: the chain's last answer when
// every candidate failed.
func (f *fallbackWriter) replay() {
	copyHeader(f.dst.Header(), f.header)
	f.dst.WriteHeader(f.status)
	_, _ = f.dst.Write(f.buf.Bytes())
}

func copyHeader(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}
