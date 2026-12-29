// SPDX-License-Identifier: AGPL-3.0-or-later

package middleware

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ZephyrexDev/ai-gateway-go/internal/auth"
	"github.com/ZephyrexDev/ai-gateway-go/internal/tokenauth"
)

// A JWT-shaped string (header {"alg":"RS256"}); the stub verifier decides its fate.
const fakeJWT = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.c2ln"

type stubVerifier struct {
	id  tokenauth.Identity
	err error
	n   int
}

func (s *stubVerifier) Verify(_ context.Context, _ string) (tokenauth.Identity, error) {
	s.n++
	return s.id, s.err
}

func TestVirtualKeyAuthAdmitsProviderTokensByGroup(t *testing.T) {
	env := map[string]string{"K": "sk-agent"}
	mgr, err := auth.NewManager([]auth.KeySpec{
		{ID: "agents", KeyEnv: "K"},
		{ID: "readers", TokenOnly: true, AllowedMCPServices: []string{"netbox"}},
	}, nil, "", nil, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ConfigureTokenGroups([]auth.GroupKey{{Group: "AI Readers", KeyID: "readers"}}); err != nil {
		t.Fatal(err)
	}

	var seen *auth.Principal
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = auth.FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	call := func(tv TokenVerifier, bearer string) int {
		seen = nil
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		VirtualKeyAuth(mgr, tv)(next).ServeHTTP(rec, req)
		return rec.Code
	}

	sv := &stubVerifier{id: tokenauth.Identity{User: "netbox-bot", Groups: []string{"AI Readers"}}}
	if code := call(sv, fakeJWT); code != http.StatusOK || seen == nil || seen.KeyID != "readers" || seen.Tags["user"] != "netbox-bot" {
		t.Fatalf("mapped token: code=%d principal=%+v", code, seen)
	}
	// Virtual keys keep working beside token auth and never reach the verifier.
	before := sv.n
	if code := call(sv, "sk-agent"); code != http.StatusOK || seen.KeyID != "agents" || sv.n != before {
		t.Fatalf("virtual key: code=%d principal=%+v verifier calls=%d", code, seen, sv.n-before)
	}
	if code := call(&stubVerifier{id: tokenauth.Identity{User: "x", Groups: []string{"Staff"}}}, fakeJWT); code != http.StatusUnauthorized {
		t.Fatalf("unmapped group: %d", code)
	}
	if code := call(&stubVerifier{err: fmt.Errorf("%w: expired", tokenauth.ErrInvalidToken)}, fakeJWT); code != http.StatusUnauthorized {
		t.Fatalf("invalid token: %d", code)
	}
	if code := call(&stubVerifier{err: fmt.Errorf("%w: down", tokenauth.ErrUnavailable)}, fakeJWT); code != http.StatusServiceUnavailable {
		t.Fatalf("provider down: %d", code)
	}
	// Without token auth configured, a JWT is just an unknown virtual key.
	if code := call(nil, fakeJWT); code != http.StatusUnauthorized {
		t.Fatalf("token auth off: %d", code)
	}
}
