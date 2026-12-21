// SPDX-License-Identifier: AGPL-3.0-or-later

// Package adminui serves the gateway's browser admin UI behind an OpenID
// Connect sign-in (Authentik), using only the standard library.
//
// Sign-in is the authorization code flow with PKCE, state and nonce. The ID
// token is taken straight from the provider's token endpoint over TLS, which
// OpenID Connect Core 3.1.3.7 accepts in place of checking its signature;
// its issuer, audience, expiry and nonce are still checked. A signed-in
// admin carries an HMAC-signed session cookie whose key comes from the
// environment, so sessions survive a config hot reload.
package adminui

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
)

const (
	// SessionCookie holds a signed-in admin's session.
	SessionCookie = "aigw_admin"
	loginCookie   = "aigw_oidc_login"
	// CSRFHeader must accompany any cookie-authenticated request that changes
	// state. A cross-site page cannot set it without a CORS preflight, which
	// the gateway never grants.
	CSRFHeader = "X-Requested-With"
	// CSRFValue is the value the UI sends in CSRFHeader.
	CSRFValue = "aigw"

	loginTTL       = 10 * time.Minute
	defaultSession = 8 * time.Hour
	minKeyBytes    = 32
)

// Session is a signed-in admin.
type Session struct {
	Subject string `json:"sub"`
	Email   string `json:"email,omitempty"`
	Name    string `json:"name,omitempty"`
	Expires int64  `json:"exp"`
}

type loginState struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Expires  int64  `json:"exp"`
}

type discovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	EndSessionEndpoint    string `json:"end_session_endpoint"`
}

// OIDC signs admins in against one OpenID Connect provider.
type OIDC struct {
	cfg        config.OIDCConfig
	secret     string
	key        []byte
	sessionTTL time.Duration
	secure     bool
	client     *http.Client
	now        func() time.Time

	mu   sync.Mutex
	disc *discovery
}

// New builds the sign-in from cfg, reading the client secret and session key
// from the environment. A nil client uses one with a 15 s timeout.
func New(cfg config.OIDCConfig, client *http.Client) (*OIDC, error) {
	key := os.Getenv(cfg.SessionKeyEnv)
	if len(key) < minKeyBytes {
		return nil, fmt.Errorf("admin UI: env %s must hold a session key of at least %d bytes", cfg.SessionKeyEnv, minKeyBytes)
	}
	var secret string
	if cfg.ClientSecretEnv != "" {
		secret = os.Getenv(cfg.ClientSecretEnv)
		if secret == "" {
			return nil, fmt.Errorf("admin UI: env %s (client secret) is empty", cfg.ClientSecretEnv)
		}
	}
	redirect, err := url.Parse(cfg.RedirectURL)
	if err != nil || redirect.Host == "" {
		return nil, fmt.Errorf("admin UI: invalid redirect_url %q", cfg.RedirectURL)
	}
	ttl := defaultSession
	if cfg.SessionHours > 0 {
		ttl = time.Duration(cfg.SessionHours) * time.Hour
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &OIDC{
		cfg:        cfg,
		secret:     secret,
		key:        []byte(key),
		sessionTTL: ttl,
		secure:     redirect.Scheme == "https",
		client:     client,
		now:        time.Now,
	}, nil
}

func (o *OIDC) discover(ctx context.Context) (*discovery, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.disc != nil {
		return o.disc, nil
	}
	u := strings.TrimRight(o.cfg.Issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build discovery request: %w", err)
	}
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch OIDC discovery: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OIDC discovery: %s", resp.Status)
	}
	var d discovery
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
		return nil, fmt.Errorf("decode OIDC discovery: %w", err)
	}
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" || d.Issuer == "" {
		return nil, errors.New("OIDC discovery lacks issuer, authorization or token endpoint")
	}
	o.disc = &d
	return o.disc, nil
}

// Login starts a sign-in: it remembers state, nonce and the PKCE verifier in
// a short-lived signed cookie and sends the browser to the provider.
func (o *OIDC) Login(w http.ResponseWriter, r *http.Request) {
	d, err := o.discover(r.Context())
	if err != nil {
		http.Error(w, "sign-in provider unavailable", http.StatusBadGateway)
		return
	}
	ls := loginState{State: randToken(), Nonce: randToken(), Verifier: randToken(), Expires: o.now().Add(loginTTL).Unix()}
	o.setCookie(w, loginCookie, o.sign(ls), "/admin/ui/", loginTTL)
	sum := sha256.Sum256([]byte(ls.Verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {o.cfg.ClientID},
		"redirect_uri":          {o.cfg.RedirectURL},
		"scope":                 {"openid email profile"},
		"state":                 {ls.State},
		"nonce":                 {ls.Nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(d.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	http.Redirect(w, r, d.AuthorizationEndpoint+sep+q.Encode(), http.StatusFound)
}

// Callback finishes a sign-in: it checks state, exchanges the code, checks
// the ID token and the allowlists, and sets the session cookie.
func (o *OIDC) Callback(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(loginCookie)
	var ls loginState
	if err != nil || !o.verify(c.Value, &ls) || ls.Expires < o.now().Unix() {
		http.Error(w, "sign-in expired; start again at /admin/ui/login", http.StatusBadRequest)
		return
	}
	o.clearCookie(w, loginCookie, "/admin/ui/")
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		http.Error(w, "sign-in refused by the provider: "+e, http.StatusForbidden)
		return
	}
	if q.Get("state") == "" || !hmac.Equal([]byte(q.Get("state")), []byte(ls.State)) {
		http.Error(w, "sign-in state mismatch", http.StatusBadRequest)
		return
	}
	claims, err := o.exchange(r.Context(), q.Get("code"), ls)
	if err != nil {
		http.Error(w, "sign-in failed: "+err.Error(), http.StatusForbidden)
		return
	}
	if !o.allowed(claims) {
		http.Error(w, "signed in, but not an admin of this gateway", http.StatusForbidden)
		return
	}
	s := Session{Subject: claims.Subject, Email: claims.Email, Name: claims.Name, Expires: o.now().Add(o.sessionTTL).Unix()}
	o.setCookie(w, SessionCookie, o.sign(s), "/admin/", o.sessionTTL)
	http.Redirect(w, r, "/admin/ui/", http.StatusFound)
}

// Logout ends the gateway session, then the provider's when it offers an
// end-session endpoint.
func (o *OIDC) Logout(w http.ResponseWriter, r *http.Request) {
	o.clearCookie(w, SessionCookie, "/admin/")
	if d, err := o.discover(r.Context()); err == nil && d.EndSessionEndpoint != "" {
		http.Redirect(w, r, d.EndSessionEndpoint, http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "Signed out of the AI gateway admin.\n")
}

// SessionFrom returns the request's admin session, if it carries a valid one.
func (o *OIDC) SessionFrom(r *http.Request) (Session, bool) {
	c, err := r.Cookie(SessionCookie)
	if err != nil {
		return Session{}, false
	}
	var s Session
	if !o.verify(c.Value, &s) || s.Expires < o.now().Unix() || s.Subject == "" {
		return Session{}, false
	}
	return s, true
}

type idClaims struct {
	Issuer   string          `json:"iss"`
	Subject  string          `json:"sub"`
	Audience json.RawMessage `json:"aud"`
	Expires  int64           `json:"exp"`
	Nonce    string          `json:"nonce"`
	Email    string          `json:"email"`
	Name     string          `json:"name"`
	Groups   []string        `json:"groups"`
}

func (c idClaims) hasAudience(clientID string) bool {
	var one string
	if json.Unmarshal(c.Audience, &one) == nil {
		return one == clientID
	}
	var many []string
	if json.Unmarshal(c.Audience, &many) == nil {
		return slices.Contains(many, clientID)
	}
	return false
}

func (o *OIDC) exchange(ctx context.Context, code string, ls loginState) (idClaims, error) {
	if code == "" {
		return idClaims{}, errors.New("no authorization code")
	}
	d, err := o.discover(ctx)
	if err != nil {
		return idClaims{}, err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {o.cfg.RedirectURL},
		"client_id":     {o.cfg.ClientID},
		"code_verifier": {ls.Verifier},
	}
	if o.secret != "" {
		form.Set("client_secret", o.secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return idClaims{}, fmt.Errorf("build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := o.client.Do(req)
	if err != nil {
		return idClaims{}, fmt.Errorf("token request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return idClaims{}, fmt.Errorf("token endpoint: %s", resp.Status)
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok); err != nil {
		return idClaims{}, fmt.Errorf("decode token response: %w", err)
	}
	parts := strings.Split(tok.IDToken, ".")
	if len(parts) != 3 {
		return idClaims{}, errors.New("no ID token in the token response")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return idClaims{}, fmt.Errorf("decode ID token: %w", err)
	}
	var c idClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return idClaims{}, fmt.Errorf("decode ID token claims: %w", err)
	}
	switch {
	case c.Issuer != d.Issuer:
		return idClaims{}, errors.New("ID token from the wrong issuer")
	case !c.hasAudience(o.cfg.ClientID):
		return idClaims{}, errors.New("ID token for another client")
	case c.Expires < o.now().Unix():
		return idClaims{}, errors.New("ID token expired")
	case !hmac.Equal([]byte(c.Nonce), []byte(ls.Nonce)):
		return idClaims{}, errors.New("ID token nonce mismatch")
	case c.Subject == "":
		return idClaims{}, errors.New("ID token has no subject")
	}
	return c, nil
}

func (o *OIDC) allowed(c idClaims) bool {
	for _, g := range c.Groups {
		if slices.Contains(o.cfg.AllowedGroups, g) {
			return true
		}
	}
	if c.Email == "" {
		return false
	}
	for _, e := range o.cfg.AllowedEmails {
		if strings.EqualFold(e, c.Email) {
			return true
		}
	}
	return false
}

// sign encodes v as base64url JSON with an HMAC-SHA256 tag.
func (o *OIDC) sign(v any) string {
	b, _ := json.Marshal(v)
	body := base64.RawURLEncoding.EncodeToString(b)
	return body + "." + base64.RawURLEncoding.EncodeToString(o.mac(body))
}

func (o *OIDC) verify(value string, into any) bool {
	body, tag, ok := strings.Cut(value, ".")
	if !ok {
		return false
	}
	got, err := base64.RawURLEncoding.DecodeString(tag)
	if err != nil || !hmac.Equal(got, o.mac(body)) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, into) == nil
}

func (o *OIDC) mac(body string) []byte {
	m := hmac.New(sha256.New, o.key)
	_, _ = m.Write([]byte(body))
	return m.Sum(nil)
}

func (o *OIDC) setCookie(w http.ResponseWriter, name, value, path string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: path, MaxAge: int(ttl.Seconds()),
		HttpOnly: true, Secure: o.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (o *OIDC) clearCookie(w http.ResponseWriter, name, path string) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: "", Path: path, MaxAge: -1,
		HttpOnly: true, Secure: o.secure, SameSite: http.SameSiteLaxMode,
	})
}

func randToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never fails on supported platforms
	return base64.RawURLEncoding.EncodeToString(b)
}
