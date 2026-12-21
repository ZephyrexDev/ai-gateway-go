// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"net/http"
	"time"
)

// defaultUpstreamTimeout bounds how long a streaming-capable upstream may take
// to answer with response headers when a model or provider sets no timeout_sec.
const defaultUpstreamTimeout = 120 * time.Second

// upstreamTimeout turns a config timeout_sec into a duration, falling back to
// def when it is unset or not positive.
func upstreamTimeout(sec float64, def time.Duration) time.Duration {
	if sec > 0 {
		return time.Duration(sec * float64(time.Second))
	}
	return def
}

// newStreamingClient returns an HTTP client for upstreams that may stream.
//
// http.Client.Timeout covers the whole exchange, body included, so it cuts a
// long SSE completion off mid-stream. This client instead bounds only the wait
// for response headers (ResponseHeaderTimeout): a dead or stuck upstream still
// fails fast, while a stream that has started runs as long as it keeps going.
// The caller's request context still ends it when the client hangs up.
func newStreamingClient(headerTimeout time.Duration) *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: headerTimeout}}
	}
	t := base.Clone()
	t.ResponseHeaderTimeout = headerTimeout
	return &http.Client{Transport: t}
}
