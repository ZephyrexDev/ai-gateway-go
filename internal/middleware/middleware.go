// SPDX-License-Identifier: AGPL-3.0-or-later

// Package middleware provides composable HTTP middleware for ai-gateway-go
// (request IDs, structured access logging, virtual key auth with rate-limiting
// and budgets), leaving clean extension hooks for future OTel / caching layers.
package middleware

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/auth"
)

type ctxKey string

const requestIDKey ctxKey = "request_id"

// Middleware wraps an http.Handler.
type Middleware func(http.Handler) http.Handler

// Chain composes middlewares outer-to-inner around h.
func Chain(h http.Handler, mws ...Middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			h = mws[i](h)
		}
	}
	return h
}

// RequestIDFromContext returns the request ID attached by RequestID middleware.
func RequestIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(requestIDKey).(string)
	return v
}

// RequestID ensures every request carries an X-Request-ID header and context value.
func RequestID() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get("X-Request-ID")
			if id == "" {
				var b [8]byte
				_, _ = rand.Read(b[:])
				id = hex.EncodeToString(b[:])
			}
			w.Header().Set("X-Request-ID", id)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey, id)))
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Flush forwards streaming flushes (required for SSE / Streamable HTTP).
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Logging emits structured slog access logs per request.
func Logging(logger *slog.Logger) Middleware {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			keyID := ""
			if p := auth.FromContext(r.Context()); p != nil {
				keyID = p.KeyID
			}
			logger.Info("http",
				"method", r.Method,
				"path", r.URL.Path,
				"status", rec.status,
				"ms", time.Since(start).Milliseconds(),
				"key_id", keyID,
				"req_id", RequestIDFromContext(r.Context()),
			)
		})
	}
}

func writeAuthError(w http.ResponseWriter, status int, errType, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": errType},
	})
}

// VirtualKeyAuth authenticates callers against mgr, enforcing RPM/TPM limits
// and cumulative token budgets. /health, /metrics, and /admin/* are handled separately.
func VirtualKeyAuth(mgr *auth.Manager) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" || r.URL.Path == "/metrics" || strings.HasPrefix(r.URL.Path, "/admin/") {
				next.ServeHTTP(w, r)
				return
			}
			if mgr == nil || !mgr.Enabled() {
				next.ServeHTTP(w, r)
				return
			}
			tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || strings.TrimSpace(tok) == "" {
				tok = strings.TrimSpace(r.Header.Get("x-api-key"))
			}
			principal, err := mgr.Authenticate(tok)
			if err != nil {
				switch {
				case errors.Is(err, auth.ErrRateLimited):
					w.Header().Set("Retry-After", "10")
					writeAuthError(w, http.StatusTooManyRequests, "rate_limit_error", err.Error())
				case errors.Is(err, auth.ErrBudgetExceeded):
					writeAuthError(w, http.StatusPaymentRequired, "budget_exceeded_error", err.Error())
				case errors.Is(err, auth.ErrKeyExpired):
					writeAuthError(w, http.StatusUnauthorized, "authentication_error", err.Error())
				default:
					writeAuthError(w, http.StatusUnauthorized, "authentication_error", "unauthorized")
				}
				return
			}
			if principal != nil && principal.BudgetWarning {
				w.Header().Set("X-AI-Gateway-Budget-Warning", "true")
			}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
		})
	}
}
