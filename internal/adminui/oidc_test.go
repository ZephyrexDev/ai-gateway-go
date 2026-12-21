// SPDX-License-Identifier: AGPL-3.0-or-later

package adminui

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
)

func testCfg() config.OIDCConfig {
	return config.OIDCConfig{
		Issuer: "https://auth.example.test/application/o/aigw/", ClientID: "aigw",
		RedirectURL: "https://gw.example.test/admin/ui/callback", SessionKeyEnv: "AIGW_UNIT_SESSION_KEY",
		AllowedGroups: []string{"admins"}, AllowedEmails: []string{"Boss@Example.test"},
	}
}

func TestNewNeedsALongSessionKey(t *testing.T) {
	t.Setenv("AIGW_UNIT_SESSION_KEY", "short")
	if _, err := New(testCfg(), nil); err == nil {
		t.Fatal("a short session key was accepted")
	}
	t.Setenv("AIGW_UNIT_SESSION_KEY", strings.Repeat("x", 32))
	o, err := New(testCfg(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !o.secure {
		t.Fatal("an https redirect should give Secure cookies")
	}
}

func TestSignVerify(t *testing.T) {
	t.Setenv("AIGW_UNIT_SESSION_KEY", strings.Repeat("x", 32))
	o, _ := New(testCfg(), nil)
	v := o.sign(Session{Subject: "u", Expires: time.Now().Add(time.Hour).Unix()})

	var s Session
	if !o.verify(v, &s) || s.Subject != "u" {
		t.Fatalf("round trip failed: %+v", s)
	}
	_, tag, _ := strings.Cut(v, ".")
	forged, _ := json.Marshal(Session{Subject: "admin", Expires: s.Expires})
	if o.verify(base64.RawURLEncoding.EncodeToString(forged)+"."+tag, &s) {
		t.Fatal("a changed body verified under the old tag")
	}

	t.Setenv("AIGW_UNIT_SESSION_KEY", strings.Repeat("y", 32))
	other, _ := New(testCfg(), nil)
	if other.verify(v, &s) {
		t.Fatal("a cookie verified under a different key")
	}
}

func TestAllowed(t *testing.T) {
	t.Setenv("AIGW_UNIT_SESSION_KEY", strings.Repeat("x", 32))
	o, _ := New(testCfg(), nil)
	cases := []struct {
		name string
		c    idClaims
		want bool
	}{
		{"allowed group", idClaims{Groups: []string{"staff", "admins"}}, true},
		{"allowed email, any case", idClaims{Email: "boss@example.TEST"}, true},
		{"neither", idClaims{Groups: []string{"staff"}, Email: "someone@example.test"}, false},
		{"nothing", idClaims{}, false},
	}
	for _, tc := range cases {
		if got := o.allowed(tc.c); got != tc.want {
			t.Errorf("%s: allowed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAudience(t *testing.T) {
	cases := []struct {
		aud  string
		want bool
	}{
		{`"aigw"`, true},
		{`["other","aigw"]`, true},
		{`"other"`, false},
		{`["other"]`, false},
	}
	for _, tc := range cases {
		c := idClaims{Audience: json.RawMessage(tc.aud)}
		if got := c.hasAudience("aigw"); got != tc.want {
			t.Errorf("aud %s: %v, want %v", tc.aud, got, tc.want)
		}
	}
}
