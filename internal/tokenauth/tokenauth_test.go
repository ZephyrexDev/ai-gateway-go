// SPDX-License-Identifier: AGPL-3.0-or-later

package tokenauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type testIssuer struct {
	t    *testing.T
	srv  *httptest.Server
	mu   sync.Mutex
	jwks []map[string]string
	hits int
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	ti := &testIssuer{t: t}
	mux := http.NewServeMux()
	mux.HandleFunc("/application/o/ai-gateway/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": ti.issuer(), "jwks_uri": ti.srv.URL + "/application/o/ai-gateway/jwks/"})
	})
	mux.HandleFunc("/application/o/ai-gateway/jwks/", func(w http.ResponseWriter, _ *http.Request) {
		ti.mu.Lock()
		defer ti.mu.Unlock()
		ti.hits++
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": ti.jwks})
	})
	ti.srv = httptest.NewServer(mux)
	t.Cleanup(ti.srv.Close)
	return ti
}

func (ti *testIssuer) issuer() string { return ti.srv.URL + "/application/o/ai-gateway/" }

func (ti *testIssuer) publish(keys ...map[string]string) {
	ti.mu.Lock()
	defer ti.mu.Unlock()
	ti.jwks = keys
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func rsaJWK(kid string, k *rsa.PrivateKey) map[string]string {
	return map[string]string{"kty": "RSA", "kid": kid, "use": "sig", "n": b64(k.N.Bytes()), "e": b64(big.NewInt(int64(k.E)).Bytes())}
}

func ecJWK(kid string, k *ecdsa.PrivateKey) map[string]string {
	x, y := make([]byte, 32), make([]byte, 32)
	k.X.FillBytes(x)
	k.Y.FillBytes(y)
	return map[string]string{"kty": "EC", "kid": kid, "use": "sig", "crv": "P-256", "x": b64(x), "y": b64(y)}
}

func encode(t *testing.T, header, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	return b64(h) + "." + b64(c)
}

func signRS(t *testing.T, k *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	in := encode(t, map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"}, claims)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, d[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + b64(sig)
}

func signES(t *testing.T, k *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	in := encode(t, map[string]any{"alg": "ES256", "kid": kid}, claims)
	d := sha256.Sum256([]byte(in))
	r, s, err := ecdsa.Sign(rand.Reader, k, d[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return in + "." + b64(sig)
}

func TestVerifyAcceptsOnlyIssuerSignedTokensForThisGateway(t *testing.T) {
	ti := newTestIssuer(t)
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	ek, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ti.publish(rsaJWK("r1", rk), ecJWK("e1", ek))

	now := time.Unix(1_800_000_000, 0)
	v, err := New(Config{Issuer: ti.issuer(), Audiences: []string{"gw-client"}}, ti.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	v.now = func() time.Time { return now }
	good := map[string]any{
		"iss": ti.issuer(), "aud": "gw-client", "sub": "abc123", "preferred_username": "netbox-bot",
		"groups": []string{"AI Readers", "Staff"}, "exp": now.Add(5 * time.Minute).Unix(),
	}
	with := func(k string, val any) map[string]any {
		c := map[string]any{}
		for kk, vv := range good {
			c[kk] = vv
		}
		if val == nil {
			delete(c, k)
		} else {
			c[k] = val
		}
		return c
	}
	ctx := context.Background()

	id, err := v.Verify(ctx, signRS(t, rk, "r1", good))
	if err != nil || id.User != "netbox-bot" || strings.Join(id.Groups, ",") != "AI Readers,Staff" {
		t.Fatalf("RS256: id=%+v err=%v", id, err)
	}
	if _, err := v.Verify(ctx, signES(t, ek, "e1", with("aud", []string{"other", "gw-client"}))); err != nil {
		t.Fatalf("ES256 with an audience list: %v", err)
	}
	id, err = v.Verify(ctx, signRS(t, rk, "r1", with("preferred_username", nil)))
	if err != nil || id.User != "abc123" {
		t.Fatalf("user falls back to sub: id=%+v err=%v", id, err)
	}

	bad := map[string]string{
		"wrong audience": signRS(t, rk, "r1", with("aud", "someone-else")),
		"wrong issuer":   signRS(t, rk, "r1", with("iss", "https://evil.example/")),
		"expired":        signRS(t, rk, "r1", with("exp", now.Add(-2*time.Minute).Unix())),
		"no exp":         signRS(t, rk, "r1", with("exp", nil)),
		"not yet valid":  signRS(t, rk, "r1", with("nbf", now.Add(5*time.Minute).Unix())),
		"RSA key, EC kid": func() string {
			in := encode(t, map[string]any{"alg": "RS256", "kid": "e1"}, good)
			d := sha256.Sum256([]byte(in))
			sig, _ := rsa.SignPKCS1v15(rand.Reader, rk, crypto.SHA256, d[:])
			return in + "." + b64(sig)
		}(),
		"alg none": encode(t, map[string]any{"alg": "none"}, good) + ".x",
		"HS256 signed with the public modulus": func() string {
			in := encode(t, map[string]any{"alg": "HS256", "kid": "r1"}, good)
			mac := hmac.New(sha256.New, rk.N.Bytes())
			mac.Write([]byte(in))
			return in + "." + b64(mac.Sum(nil))
		}(),
		"tampered claims": func() string {
			tok := signRS(t, rk, "r1", good)
			parts := strings.Split(tok, ".")
			c, _ := json.Marshal(with("groups", []string{"Admins"}))
			return parts[0] + "." + b64(c) + "." + parts[2]
		}(),
	}
	for name, tok := range bad {
		if _, err := v.Verify(ctx, tok); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: want ErrInvalidToken, got %v", name, err)
		}
	}
}

func TestVerifyRereadsKeysForANewKeyIDAndSurvivesAnOutage(t *testing.T) {
	ti := newTestIssuer(t)
	k1, _ := rsa.GenerateKey(rand.Reader, 2048)
	k2, _ := rsa.GenerateKey(rand.Reader, 2048)
	ti.publish(rsaJWK("k1", k1))

	now := time.Unix(1_800_000_000, 0)
	v, _ := New(Config{Issuer: ti.issuer(), Audiences: []string{"gw"}}, ti.srv.Client())
	v.now = func() time.Time { return now }
	claims := map[string]any{"iss": ti.issuer(), "aud": "gw", "sub": "s", "exp": now.Add(time.Hour).Unix()}
	ctx := context.Background()

	if _, err := v.Verify(ctx, signRS(t, k1, "k1", claims)); err != nil {
		t.Fatal(err)
	}
	// The provider rotates to k2. Within MinRefresh an unknown kid is refused without a re-read.
	ti.publish(rsaJWK("k1", k1), rsaJWK("k2", k2))
	if _, err := v.Verify(ctx, signRS(t, k2, "k2", claims)); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("unknown kid inside MinRefresh: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := v.Verify(ctx, signRS(t, k2, "k2", claims)); err != nil {
		t.Fatalf("rotated key after MinRefresh: %v", err)
	}
	// The provider goes down: keys already held keep working past the refresh interval.
	ti.srv.Close()
	now = now.Add(2 * time.Hour)
	claims["exp"] = now.Add(time.Hour).Unix()
	if _, err := v.Verify(ctx, signRS(t, k1, "k1", claims)); err != nil {
		t.Fatalf("held keys during an outage: %v", err)
	}
}

func TestVerifyBeforeAnyKeysIsUnavailable(t *testing.T) {
	ti := newTestIssuer(t)
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	iss := ti.issuer()
	ti.srv.Close()
	v, _ := New(Config{Issuer: iss, Audiences: []string{"gw"}}, nil)
	_, err := v.Verify(context.Background(), signRS(t, k, "k", map[string]any{"iss": iss, "aud": "gw", "exp": time.Now().Add(time.Hour).Unix()}))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
}

func TestLooksLikeJWT(t *testing.T) {
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	if !LooksLikeJWT(signRS(t, k, "k", map[string]any{"a": 1})) {
		t.Error("a signed JWT should look like one")
	}
	for _, s := range []string{"sk-zeph-123", "a.b.c", "", "eyJhbGciOiJSUzI1NiJ9.e30"} {
		if LooksLikeJWT(s) {
			t.Errorf("%q should not look like a JWT", s)
		}
	}
}
