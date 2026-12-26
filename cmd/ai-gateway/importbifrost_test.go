// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// minModel is the smallest model block config.Parse accepts.
const minModel = `"models":{"m":{"kind":"openai","upstream":"http://127.0.0.1:1"}}`

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestImportBifrostRefusals(t *testing.T) {
	t.Parallel()
	pg := writeConfig(t, `{`+minModel+`,"usage":{"backend":"postgres","postgres":{"dsn_env":"DST_DSN"}}}`)
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := []struct {
		name string
		cfg  string
		env  map[string]string
		want int
	}{
		{"missing config", filepath.Join(t.TempDir(), "none.json"), nil, 1},
		{"jsonl backend", writeConfig(t, `{`+minModel+`,"usage":{"log_path":"/tmp/u.jsonl"}}`), nil, 2},
		{"no destination DSN", pg, map[string]string{"SRC_DSN": "postgres://x"}, 2},
		{"no source DSN", pg, map[string]string{"DST_DSN": "postgres://x"}, 2},
	}
	for _, c := range cases {
		if got := importBifrost(c.cfg, bifrostSource{dsnEnv: "SRC_DSN", table: "logs"}, false, env(c.env)); got != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, got, c.want)
		}
	}
}

func TestImportBifrostRefusesABadSourceConfig(t *testing.T) {
	t.Parallel()
	pg := writeConfig(t, `{`+minModel+`,"usage":{"backend":"postgres","postgres":{"dsn_env":"DST_DSN"}}}`)
	env := func(k string) string { return map[string]string{"DST_DSN": "postgres://x"}[k] }
	from := bifrostSource{dsnEnv: "SRC_DSN", config: filepath.Join(t.TempDir(), "none.json"), table: "logs"}
	if got := importBifrost(pg, from, false, env); got != 2 {
		t.Fatalf("exit %d, want 2", got)
	}
}

func TestBifrostConfigDSN(t *testing.T) {
	t.Parallel()
	good := writeConfig(t, `{"config_store":{},"logs_store":{"enabled":true,"type":"postgres","config":{"host":"10.0.0.5","port":"5432","user":"bifrost","password":"p@ss:w/rd","db_name":"bifrost","ssl_mode":"disable"}}}`)
	dsn, err := bifrostConfigDSN(good)
	if err != nil || dsn != "postgres://bifrost:p%40ss%3Aw%2Frd@10.0.0.5:5432/bifrost?sslmode=disable" {
		t.Fatalf("dsn = %q, %v", dsn, err)
	}
	numeric := writeConfig(t, `{"logs_store":{"type":"postgres","config":{"host":"db","port":6543,"user":"u","password":"","db_name":"d"}}}`)
	if dsn, err = bifrostConfigDSN(numeric); err != nil || dsn != "postgres://u:@db:6543/d" {
		t.Fatalf("numeric port dsn = %q, %v", dsn, err)
	}
	noPort := writeConfig(t, `{"logs_store":{"type":"postgres","config":{"host":"db","user":"u","db_name":"d"}}}`)
	if dsn, err = bifrostConfigDSN(noPort); err != nil || !strings.Contains(dsn, "@db:5432/") {
		t.Fatalf("default port dsn = %q, %v", dsn, err)
	}
	for name, body := range map[string]string{
		"not json":  `{oops`,
		"sqlite":    `{"logs_store":{"type":"sqlite","config":{"path":"/x"}}}`,
		"no host":   `{"logs_store":{"type":"postgres","config":{"user":"u","db_name":"d"}}}`,
		"bad port":  `{"logs_store":{"type":"postgres","config":{"host":"db","port":"five","user":"u","db_name":"d"}}}`,
		"no stores": `{}`,
	} {
		if _, err := bifrostConfigDSN(writeConfig(t, body)); err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: error echoes content: %v", name, err)
		}
	}
	if _, err := bifrostConfigDSN(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing file: no error")
	}
}
