// SPDX-License-Identifier: AGPL-3.0-or-later

package gateway

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProvider is a minimal OpenID Connect provider: discovery, and a token
// endpoint that checks the code, client secret and PKCE verifier.
type fakeProvider struct {
	srv *httptest.Server

	mu        sync.Mutex
	challenge string
	nonce     string
	groups    []string
	email     string
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	idp := &fakeProvider{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 idp.srv.URL,
			"authorization_endpoint": idp.srv.URL + "/authorize",
			"token_endpoint":         idp.srv.URL + "/token",
		})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		idp.mu.Lock()
		defer idp.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if r.PostForm.Get("code") != "good-code" || r.PostForm.Get("client_secret") != "client-secret" ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != idp.challenge {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		claims, _ := json.Marshal(map[string]any{
			"iss": idp.srv.URL, "sub": "u-1", "aud": "aigw", "exp": time.Now().Add(time.Hour).Unix(),
			"nonce": idp.nonce, "email": idp.email, "groups": idp.groups,
		})
		_ = json.NewEncoder(w).Encode(map[string]string{
			"id_token": "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig",
		})
	})
	idp.srv = httptest.NewServer(mux)
	t.Cleanup(idp.srv.Close)
	return idp
}

func adminUIGateway(t *testing.T, idp *fakeProvider) *Reloadable {
	t.Helper()
	t.Setenv("AIGW_TEST_ADMIN_KEY", "admin-tok")
	t.Setenv("AIGW_TEST_SESSION_KEY", strings.Repeat("k", 48))
	t.Setenv("AIGW_TEST_OIDC_SECRET", "client-secret")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	raw, _ := json.Marshal(map[string]any{
		"auth": map[string]any{
			"admin_key_env": "AIGW_TEST_ADMIN_KEY",
			"oidc": map[string]any{
				"issuer": idp.srv.URL, "client_id": "aigw", "client_secret_env": "AIGW_TEST_OIDC_SECRET",
				"redirect_url":    "http://gw.test/admin/ui/callback",
				"session_key_env": "AIGW_TEST_SESSION_KEY",
				"allowed_groups":  []string{"ai-gateway-admins"},
			},
		},
		"usage":  map[string]any{"log_path": filepath.Join(dir, "usage.jsonl")},
		"models": map[string]any{"m": map[string]any{"kind": "openai", "upstream": "http://127.0.0.1:1"}},
	})
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	rel, err := NewReloadable(cfgPath, AllEnabled())
	if err != nil {
		t.Fatalf("NewReloadable: %v", err)
	}
	t.Cleanup(func() { _ = rel.Close() })
	return rel
}

func serve(t *testing.T, h http.Handler, method, target string, cookies []*http.Cookie, hdr map[string]string, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

// signIn drives login -> provider -> callback and returns the callback's response.
func signIn(t *testing.T, gw http.Handler, idp *fakeProvider, code string) *httptest.ResponseRecorder {
	t.Helper()
	login := serve(t, gw, http.MethodGet, "/admin/ui/login", nil, nil, "")
	if login.Code != http.StatusFound {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	loc, _ := url.Parse(login.Header().Get("Location"))
	q := loc.Query()
	if !strings.HasPrefix(loc.String(), idp.srv.URL+"/authorize?") || q.Get("code_challenge_method") != "S256" ||
		q.Get("client_id") != "aigw" || q.Get("redirect_uri") != "http://gw.test/admin/ui/callback" {
		t.Fatalf("authorize redirect = %s", loc)
	}
	idp.mu.Lock()
	idp.challenge, idp.nonce = q.Get("code_challenge"), q.Get("nonce")
	idp.mu.Unlock()
	lc := cookieNamed(login, "aigw_oidc_login")
	if lc == nil {
		t.Fatal("login set no state cookie")
	}
	cb := "/admin/ui/callback?" + url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
	return serve(t, gw, http.MethodGet, cb, []*http.Cookie{lc}, nil, "")
}

func TestAdminUISignInAndSession(t *testing.T) {
	idp := newFakeProvider(t)
	idp.groups, idp.email = []string{"staff", "ai-gateway-admins"}, "ops@example.test"
	gw := adminUIGateway(t, idp)

	// Not signed in: the page sends the browser to sign in, the API refuses.
	if rec := serve(t, gw, http.MethodGet, "/admin/ui/", nil, nil, ""); rec.Code != http.StatusFound ||
		rec.Header().Get("Location") != "/admin/ui/login" {
		t.Fatalf("anonymous page: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := serve(t, gw, http.MethodGet, "/admin/keys", nil, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous API: %d", rec.Code)
	}

	cb := signIn(t, gw, idp, "good-code")
	if cb.Code != http.StatusFound || cb.Header().Get("Location") != "/admin/ui/" {
		t.Fatalf("callback: %d %s", cb.Code, cb.Body.String())
	}
	sess := cookieNamed(cb, "aigw_admin")
	if sess == nil || !sess.HttpOnly || sess.SameSite != http.SameSiteLaxMode || sess.Path != "/admin/" {
		t.Fatalf("session cookie = %+v", sess)
	}
	jar := []*http.Cookie{sess}

	if rec := serve(t, gw, http.MethodGet, "/admin/ui/", jar, nil, ""); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "AI Gateway admin") || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("page: %d", rec.Code)
	}
	if rec := serve(t, gw, http.MethodGet, "/admin/ui/me", jar, nil, ""); !strings.Contains(rec.Body.String(), "ops@example.test") {
		t.Fatalf("me: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(t, gw, http.MethodGet, "/admin/keys", jar, nil, ""); rec.Code != http.StatusOK {
		t.Fatalf("GET with session: %d %s", rec.Code, rec.Body.String())
	}

	// A state change on the cookie alone is refused; with the header it runs.
	key := `{"id":"ui-made","secret":"ui-secret"}`
	if rec := serve(t, gw, http.MethodPost, "/admin/keys", jar, nil, key); rec.Code != http.StatusForbidden {
		t.Fatalf("POST without CSRF header: %d", rec.Code)
	}
	if rec := serve(t, gw, http.MethodPost, "/admin/keys", jar, map[string]string{"X-Requested-With": "aigw"}, key); rec.Code != http.StatusOK {
		t.Fatalf("POST with CSRF header: %d %s", rec.Code, rec.Body.String())
	}

	// The admin Bearer key still works, without the header.
	if rec := serve(t, gw, http.MethodDelete, "/admin/keys/ui-made", nil, map[string]string{"Authorization": "Bearer admin-tok"}, ""); rec.Code != http.StatusOK {
		t.Fatalf("DELETE with admin key: %d %s", rec.Code, rec.Body.String())
	}

	// A tampered session is no session.
	bad := *sess
	bad.Value = strings.Replace(bad.Value, ".", "x.", 1)
	if rec := serve(t, gw, http.MethodGet, "/admin/keys", []*http.Cookie{&bad}, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered session: %d", rec.Code)
	}

	// Logout clears the cookie.
	out := serve(t, gw, http.MethodGet, "/admin/ui/logout", jar, nil, "")
	cleared := false
	for _, c := range out.Result().Cookies() {
		cleared = cleared || (c.Name == "aigw_admin" && c.MaxAge < 0)
	}
	if !cleared {
		t.Fatal("logout did not clear the session cookie")
	}
}

func TestAdminUIRefusesOutsiders(t *testing.T) {
	cases := []struct {
		name   string
		groups []string
		code   string
		want   int
	}{
		{"not in an allowed group", []string{"staff"}, "good-code", http.StatusForbidden},
		{"code refused by the provider", []string{"ai-gateway-admins"}, "bad-code", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idp := newFakeProvider(t)
			idp.groups = tc.groups
			gw := adminUIGateway(t, idp)
			cb := signIn(t, gw, idp, tc.code)
			if cb.Code != tc.want || cookieNamed(cb, "aigw_admin") != nil {
				t.Fatalf("callback: %d (session set: %v)", cb.Code, cookieNamed(cb, "aigw_admin") != nil)
			}
		})
	}
}

func TestAdminUICallbackNeedsItsLoginState(t *testing.T) {
	idp := newFakeProvider(t)
	idp.groups = []string{"ai-gateway-admins"}
	gw := adminUIGateway(t, idp)
	// A callback with no login cookie (forged or replayed) never signs in.
	rec := serve(t, gw, http.MethodGet, "/admin/ui/callback?code=good-code&state=anything", nil, nil, "")
	if rec.Code != http.StatusBadRequest || cookieNamed(rec, "aigw_admin") != nil {
		t.Fatalf("callback without state cookie: %d", rec.Code)
	}
}
