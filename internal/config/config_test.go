// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfigParseLoadAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gw.json")
	raw := `{
		"mcp": {
			"services": {
				"opnsense": {
					"default_client": "zephyrex",
					"clients": {
						"zephyrex": {
							"primary": "house",
							"sites": {
								"house": {"url": "http://house/mcp"},
								"shop":  {"url": "http://shop/mcp"}
							}
						},
						"globex": {"url": "http://globex/mcp", "token_env": "GLOBEX_TOK"}
					}
				}
			}
		}
	}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	opn := cfg.MCP.Services["opnsense"]
	if !opn.IsMultiTarget() {
		t.Fatal("expected multi-target")
	}
	key, site, err := opn.Resolve("globex")
	if err != nil || key != "globex.main" {
		t.Fatalf("Resolve globex: key=%q err=%v", key, err)
	}
	hdrs := site.ResolvedHeaders(func(k string) string {
		if k == "GLOBEX_TOK" {
			return "secret"
		}
		return ""
	})
	if hdrs["Authorization"] != "Bearer secret" {
		t.Fatalf("unexpected headers: %v", hdrs)
	}

	// Validation failures.
	if _, err := Parse([]byte(`{}`), dir); err == nil {
		t.Fatal("expected empty config error")
	}
	if _, err := Parse([]byte(`{"mcp":{"services":{"s":{"url":""}}}}`), dir); err == nil {
		t.Fatal("expected empty url error")
	}
	if _, _, err := opn.Resolve("zephyrex.unknown"); err == nil {
		t.Fatal("expected unknown site error")
	}
	if _, _, err := opn.Resolve("a.b.c"); err == nil {
		t.Fatal("expected invalid target format error")
	}
}

func TestTokenAuthValidation(t *testing.T) {
	base := func(tokenAuth string) string {
		return `{
			"auth": {
				"virtual_keys": [{"id": "readers", "token_only": true, "allowed_mcp_services": ["netbox"]}],
				"token_auth": ` + tokenAuth + `
			},
			"mcp": {"services": {"netbox": {"url": "http://netbox/mcp"}}}
		}`
	}
	good := `{"issuer": "https://auth.example/application/o/ai-gateway/", "audiences": ["gw"], "groups": [{"group": "AI Readers", "key_id": "readers"}]}`
	cfg, err := Parse([]byte(base(good)), t.TempDir())
	if err != nil {
		t.Fatalf("valid token_auth: %v", err)
	}
	if ta := cfg.Auth.TokenAuth; ta == nil || ta.Groups[0].KeyID != "readers" || !cfg.Auth.VirtualKeys[0].TokenOnly {
		t.Fatalf("token_auth not parsed: %+v", cfg.Auth)
	}
	for name, ta := range map[string]string{
		"no issuer":   `{"audiences": ["gw"], "groups": [{"group": "g", "key_id": "readers"}]}`,
		"no audience": `{"issuer": "https://a/", "groups": [{"group": "g", "key_id": "readers"}]}`,
		"no groups":   `{"issuer": "https://a/", "audiences": ["gw"]}`,
		"unknown key": `{"issuer": "https://a/", "audiences": ["gw"], "groups": [{"group": "g", "key_id": "nope"}]}`,
		"empty group": `{"issuer": "https://a/", "audiences": ["gw"], "groups": [{"group": "", "key_id": "readers"}]}`,
	} {
		if _, err := Parse([]byte(base(ta)), t.TempDir()); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
}
