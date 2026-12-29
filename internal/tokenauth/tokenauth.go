// SPDX-License-Identifier: AGPL-3.0-or-later

// Package tokenauth verifies OpenID Connect access tokens (JWTs) issued by an
// identity provider such as Authentik, so a caller can use /v1 and /mcp with a
// token from the provider instead of a gateway virtual key.
//
// Only asymmetric signatures are accepted (RS256/384/512, ES256/384/512),
// checked against the keys the issuer publishes at its discovery document's
// jwks_uri. HMAC and "none" tokens are refused, so a token is valid only if the
// issuer signed it. The issuer, audience, expiry and not-before are checked.
package tokenauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

var (
	// ErrInvalidToken means the token is malformed, unsigned, wrongly signed,
	// expired, or for another issuer or audience.
	ErrInvalidToken = errors.New("invalid token")
	// ErrUnavailable means the issuer's discovery document or keys could not be read.
	ErrUnavailable = errors.New("identity provider unavailable")
)

// fetchTimeout bounds one discovery + keys read.
const fetchTimeout = 10 * time.Second

// Config configures a Verifier.
type Config struct {
	// Issuer must equal the token's iss claim and the discovery document's issuer.
	// For Authentik it is https://<authentik>/application/o/<application slug>/.
	Issuer string
	// Audiences lists accepted aud values (the provider's client ids); at least one is required.
	Audiences []string
	// GroupsClaim names the claim holding the caller's groups (default "groups").
	GroupsClaim string
	// UserClaim names the claim identifying the caller in usage records
	// (default "preferred_username", falling back to "sub").
	UserClaim string
	// Leeway tolerates clock skew on exp and nbf (default 60 s).
	Leeway time.Duration
	// RefreshInterval re-reads the issuer's keys (default 1 h). An unknown key id
	// triggers an early re-read, at most once per MinRefresh (default 1 min).
	RefreshInterval time.Duration
	MinRefresh      time.Duration
}

// Identity is what a valid token says about its caller.
type Identity struct {
	User   string
	Groups []string
}

// Verifier checks tokens against one issuer. It is safe for concurrent use.
type Verifier struct {
	cfg    Config
	client *http.Client
	now    func() time.Time

	mu        sync.Mutex
	keys      map[string]crypto.PublicKey // by kid ("" for a key without one)
	fetchedAt time.Time
	lastTry   time.Time
}

// New builds a Verifier. Discovery and keys are read on first use, so the
// gateway starts even while the identity provider is down.
func New(cfg Config, client *http.Client) (*Verifier, error) {
	cfg.Issuer = strings.TrimSpace(cfg.Issuer)
	if cfg.Issuer == "" {
		return nil, errors.New("tokenauth: issuer is required")
	}
	if len(cfg.Audiences) == 0 {
		return nil, errors.New("tokenauth: at least one audience is required")
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if cfg.UserClaim == "" {
		cfg.UserClaim = "preferred_username"
	}
	if cfg.Leeway <= 0 {
		cfg.Leeway = time.Minute
	}
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = time.Hour
	}
	if cfg.MinRefresh <= 0 {
		cfg.MinRefresh = time.Minute
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Verifier{cfg: cfg, client: client, now: time.Now}, nil
}

// LooksLikeJWT reports whether tok has the shape of a compact JWS (three
// base64url parts, the first a JSON header), so a caller can tell a provider
// token from a gateway virtual key without trying to verify it.
func LooksLikeJWT(tok string) bool {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	var h struct {
		Alg string `json:"alg"`
	}
	return json.Unmarshal(raw, &h) == nil && h.Alg != ""
}

type header struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

// Verify checks raw and returns its caller's identity.
func (v *Verifier) Verify(ctx context.Context, raw string) (Identity, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return Identity{}, fmt.Errorf("%w: not a compact JWS", ErrInvalidToken)
	}
	var h header
	if err := decodeJSONPart(parts[0], &h); err != nil {
		return Identity{}, fmt.Errorf("%w: header: %w", ErrInvalidToken, err)
	}
	hash, family, ok := algorithm(h.Alg)
	if !ok {
		return Identity{}, fmt.Errorf("%w: algorithm %q not accepted", ErrInvalidToken, h.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Identity{}, fmt.Errorf("%w: signature encoding", ErrInvalidToken)
	}
	key, err := v.key(ctx, h.Kid)
	if err != nil {
		return Identity{}, err
	}
	hasher := hash.New()
	hasher.Write([]byte(parts[0] + "." + parts[1]))
	digest := hasher.Sum(nil)
	switch family {
	case "RS":
		pub, ok := key.(*rsa.PublicKey)
		if !ok || rsa.VerifyPKCS1v15(pub, hash, digest, sig) != nil {
			return Identity{}, fmt.Errorf("%w: bad signature", ErrInvalidToken)
		}
	case "ES":
		pub, ok := key.(*ecdsa.PublicKey)
		if !ok || !verifyES(pub, digest, sig) {
			return Identity{}, fmt.Errorf("%w: bad signature", ErrInvalidToken)
		}
	}

	var claims map[string]any
	if err := decodeJSONPart(parts[1], &claims); err != nil {
		return Identity{}, fmt.Errorf("%w: claims: %w", ErrInvalidToken, err)
	}
	if err := v.checkClaims(claims); err != nil {
		return Identity{}, err
	}
	return v.identity(claims), nil
}

func (v *Verifier) checkClaims(c map[string]any) error {
	if iss, _ := c["iss"].(string); iss != v.cfg.Issuer {
		return fmt.Errorf("%w: issuer %q", ErrInvalidToken, iss)
	}
	if !audienceMatches(c["aud"], v.cfg.Audiences) {
		return fmt.Errorf("%w: audience not accepted", ErrInvalidToken)
	}
	now := v.now()
	exp, ok := numericDate(c["exp"])
	if !ok {
		return fmt.Errorf("%w: exp missing", ErrInvalidToken)
	}
	if now.After(exp.Add(v.cfg.Leeway)) {
		return fmt.Errorf("%w: expired", ErrInvalidToken)
	}
	if nbf, ok := numericDate(c["nbf"]); ok && now.Add(v.cfg.Leeway).Before(nbf) {
		return fmt.Errorf("%w: not yet valid", ErrInvalidToken)
	}
	return nil
}

func (v *Verifier) identity(c map[string]any) Identity {
	id := Identity{}
	if u, _ := c[v.cfg.UserClaim].(string); u != "" {
		id.User = u
	} else if s, _ := c["sub"].(string); s != "" {
		id.User = s
	}
	switch g := c[v.cfg.GroupsClaim].(type) {
	case []any:
		for _, x := range g {
			if s, ok := x.(string); ok && s != "" {
				id.Groups = append(id.Groups, s)
			}
		}
	case string:
		if g != "" {
			id.Groups = []string{g}
		}
	}
	return id
}

func audienceMatches(aud any, accepted []string) bool {
	var got []string
	switch a := aud.(type) {
	case string:
		got = []string{a}
	case []any:
		for _, x := range a {
			if s, ok := x.(string); ok {
				got = append(got, s)
			}
		}
	}
	for _, g := range got {
		for _, want := range accepted {
			if g == want {
				return true
			}
		}
	}
	return false
}

func numericDate(v any) (time.Time, bool) {
	f, ok := v.(float64)
	if !ok {
		return time.Time{}, false
	}
	sec := int64(f)
	return time.Unix(sec, int64((f-float64(sec))*1e9)), true
}

func algorithm(alg string) (crypto.Hash, string, bool) {
	switch alg {
	case "RS256":
		return crypto.SHA256, "RS", true
	case "RS384":
		return crypto.SHA384, "RS", true
	case "RS512":
		return crypto.SHA512, "RS", true
	case "ES256":
		return crypto.SHA256, "ES", true
	case "ES384":
		return crypto.SHA384, "ES", true
	case "ES512":
		return crypto.SHA512, "ES", true
	}
	return 0, "", false
}

// verifyES checks a JWS ECDSA signature: r||s, each the curve's byte size.
func verifyES(pub *ecdsa.PublicKey, digest, sig []byte) bool {
	size := (pub.Curve.Params().BitSize + 7) / 8
	if len(sig) != 2*size {
		return false
	}
	r := new(big.Int).SetBytes(sig[:size])
	s := new(big.Int).SetBytes(sig[size:])
	return ecdsa.Verify(pub, digest, r, s)
}

func decodeJSONPart(part string, into any) error {
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return fmt.Errorf("base64: %w", err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("json: %w", err)
	}
	return nil
}

// key returns the issuer's key for kid, reading the keys when they are stale or
// kid is unknown (rate-limited by MinRefresh).
func (v *Verifier) key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.now()
	stale := v.keys == nil || now.Sub(v.fetchedAt) > v.cfg.RefreshInterval
	k, found := v.lookup(kid)
	if (stale || !found) && now.Sub(v.lastTry) >= v.cfg.MinRefresh {
		v.lastTry = now
		keys, err := v.fetchKeys(ctx)
		if err != nil {
			if v.keys == nil {
				return nil, err
			}
			// keep serving the keys already held while the provider is unreachable
		} else {
			v.keys, v.fetchedAt = keys, now
		}
		k, found = v.lookup(kid)
	}
	if v.keys == nil {
		return nil, fmt.Errorf("%w: no keys loaded", ErrUnavailable)
	}
	if !found {
		return nil, fmt.Errorf("%w: unknown key id %q", ErrInvalidToken, kid)
	}
	return k, nil
}

func (v *Verifier) lookup(kid string) (crypto.PublicKey, bool) {
	if v.keys == nil {
		return nil, false
	}
	if k, ok := v.keys[kid]; ok {
		return k, true
	}
	if kid == "" && len(v.keys) == 1 {
		for _, k := range v.keys {
			return k, true
		}
	}
	return nil, false
}

func (v *Verifier) fetchKeys(ctx context.Context) (map[string]crypto.PublicKey, error) {
	// One caller's cancelled request must not fail the fetch every other caller is
	// waiting on, and a hung provider must not hold them for longer than fetchTimeout.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fetchTimeout)
	defer cancel()
	var disc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := v.getJSON(ctx, strings.TrimSuffix(v.cfg.Issuer, "/")+"/.well-known/openid-configuration", &disc); err != nil {
		return nil, err
	}
	if disc.Issuer != v.cfg.Issuer {
		return nil, fmt.Errorf("%w: discovery issuer %q does not match %q", ErrUnavailable, disc.Issuer, v.cfg.Issuer)
	}
	if disc.JWKSURI == "" {
		return nil, fmt.Errorf("%w: discovery has no jwks_uri", ErrUnavailable)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := v.getJSON(ctx, disc.JWKSURI, &set); err != nil {
		return nil, err
	}
	keys := make(map[string]crypto.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, err := k.publicKey()
		if err != nil {
			continue // a key we cannot use never verifies anything
		}
		keys[k.Kid] = pub
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: issuer publishes no usable signing keys", ErrUnavailable)
	}
	return keys, nil
}

func (v *Verifier) getJSON(ctx context.Context, url string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: GET %s: status %d", ErrUnavailable, url, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into); err != nil {
		return fmt.Errorf("%w: GET %s: %w", ErrUnavailable, url, err)
	}
	return nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func (k jwk) publicKey() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		n, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, fmt.Errorf("jwk n: %w", err)
		}
		e, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return nil, fmt.Errorf("jwk e: %w", err)
		}
		exp := new(big.Int).SetBytes(e)
		if !exp.IsInt64() || exp.Int64() < 3 || exp.Int64() > 1<<31-1 {
			return nil, errors.New("rsa exponent out of range")
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exp.Int64())}
		if pub.N.BitLen() < 2048 {
			return nil, errors.New("rsa key shorter than 2048 bits")
		}
		return pub, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported curve %q", k.Crv)
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, fmt.Errorf("jwk x: %w", err)
		}
		y, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, fmt.Errorf("jwk y: %w", err)
		}
		size := (curve.Params().BitSize + 7) / 8
		if len(x) != size || len(y) != size {
			return nil, errors.New("ec coordinates have the wrong length")
		}
		pub := &ecdsa.PublicKey{Curve: curve, X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
		if _, err := pub.ECDH(); err != nil { // rejects a point that is not on the curve
			return nil, fmt.Errorf("ec key: %w", err)
		}
		return pub, nil
	}
	return nil, fmt.Errorf("unsupported key type %q", k.Kty)
}
