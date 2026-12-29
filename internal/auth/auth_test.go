// SPDX-License-Identifier: AGPL-3.0-or-later

package auth

import (
	"errors"
	"testing"
)

func TestVirtualKeyACLsRateLimitsAndBudget(t *testing.T) {
	env := map[string]string{
		"ADMIN_TOK": "admin-secret",
		"KEY_ZEPH":  "sk-zeph-123",
	}
	mgr, err := NewManager([]KeySpec{
		{
			ID:                 "zephyrex-agent",
			KeyEnv:             "KEY_ZEPH",
			Client:             "zephyrex",
			AllowedModels:      []string{"qwen-*", "liquid-d1"},
			AllowedMCPServices: []string{"opnsense", "nextcloud"},
			AllowedMCPTargets:  []string{"zephyrex", "zephyrex.*"},
			RPMLimit:           2,
			MaxTokensBudget:    100,
		},
	}, nil, "ADMIN_TOK", nil, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if !mgr.AuthenticateAdmin("admin-secret") || mgr.AuthenticateAdmin("wrong") {
		t.Fatal("admin auth mismatch")
	}

	p, err := mgr.Authenticate("sk-zeph-123")
	if err != nil || p.KeyID != "zephyrex-agent" {
		t.Fatalf("auth 1: p=%v err=%v", p, err)
	}
	if !p.AllowsModel("qwen-72gb") || !p.AllowsModel("liquid-d1") || p.AllowsModel("gpt-4") {
		t.Fatal("model ACL mismatch")
	}
	if !p.AllowsMCPService("opnsense") || p.AllowsMCPService("semaphore") {
		t.Fatal("mcp service ACL mismatch")
	}
	if !p.AllowsMCPTarget("zephyrex.house") || !p.AllowsMCPTarget("zephyrex.shop") || p.AllowsMCPTarget("globex.main") {
		t.Fatal("mcp target ACL mismatch")
	}

	// Second request within RPM=2 succeeds; third hits ErrRateLimited.
	if _, err := mgr.Authenticate("sk-zeph-123"); err != nil {
		t.Fatalf("auth 2: %v", err)
	}
	if _, err := mgr.Authenticate("sk-zeph-123"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}

	// Recording tokens past MaxTokensBudget triggers ErrBudgetExceeded.
	mgr.RecordUsage("zephyrex-agent", "zephyrex", 100, 0)
	if _, err := mgr.Authenticate("sk-zeph-123"); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got %v", err)
	}

	// Runtime upsert & delete.
	if err := mgr.UpsertKey(KeySpec{ID: "dyn-1", Client: "initech"}, "sk-dyn-999"); err != nil {
		t.Fatalf("UpsertKey: %v", err)
	}
	if p2, err := mgr.Authenticate("sk-dyn-999"); err != nil || p2.Client != "initech" {
		t.Fatalf("dynamic auth: p=%v err=%v", p2, err)
	}
	if !mgr.DeleteKey("dyn-1") {
		t.Fatal("DeleteKey should return true")
	}
	if _, err := mgr.Authenticate("sk-dyn-999"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after delete, got %v", err)
	}
}

func TestAllowAnonymousMixedMode(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"KEY_NAMED": "sk-named",
		"KEY_ANON":  "sk-anon-default",
	}
	specs := []KeySpec{
		{ID: "named-key", KeyEnv: "KEY_NAMED", Client: "globex"},
		{ID: "lan-default", KeyEnv: "KEY_ANON", Client: "zephyrex", AllowedModels: []string{"24gb/*"}, RPMLimit: 1},
	}
	mgr, err := NewManager(specs, nil, "", nil, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Default: anonymous rejected.
	if _, err := mgr.Authenticate(""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized by default, got %v", err)
	}

	// Synthetic anonymous mode: empty token allowed, invalid token still rejected!
	mgr.ConfigureAnonymous(true, "")
	p, err := mgr.Authenticate("")
	if err != nil || p == nil || p.KeyID != "anonymous" {
		t.Fatalf("expected synthetic anonymous principal, got p=%+v err=%v", p, err)
	}
	if _, err := mgr.Authenticate("sk-wrong"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("invalid token must still fail in allow_anonymous mode, got %v", err)
	}
	pNamed, err := mgr.Authenticate("sk-named")
	if err != nil || pNamed == nil || pNamed.KeyID != "named-key" || pNamed.Client != "globex" {
		t.Fatalf("named token failed: p=%+v err=%v", pNamed, err)
	}

	// Attributed anonymous mode: maps empty token to "lan-default" and enforces its ACL & RPM.
	mgr.ConfigureAnonymous(true, "lan-default")
	pLan, err := mgr.Authenticate("")
	if err != nil || pLan == nil || pLan.KeyID != "lan-default" || !pLan.AllowsModel("24gb/qwen") || pLan.AllowsModel("72gb/qwen") {
		t.Fatalf("unexpected lan-default principal: p=%+v err=%v", pLan, err)
	}
	// Second anonymous request hits lan-default's RPMLimit=1.
	if _, err := mgr.Authenticate(""); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on lan-default, got %v", err)
	}
}

func TestPrincipalAllowsMCPTool(t *testing.T) {
	readOnly := &Principal{
		AllowedMCPTools: []string{"netbox:netbox_get_*", "netbox:netbox_search_objects", "*:ping"},
		DeniedMCPTools:  []string{"netbox:netbox_get_secret*"},
	}
	cases := []struct {
		service, tool string
		want          bool
	}{
		{"netbox", "netbox_get_objects", true},
		{"netbox", "netbox_search_objects", true},
		{"netbox", "netbox_create_object", false},
		{"netbox", "netbox_get_secrets", false}, // deny wins over the allow prefix
		{"semaphore", "ping", true},             // "*" service part
		{"semaphore", "run_task", false},
	}
	for _, c := range cases {
		if got := readOnly.AllowsMCPTool(c.service, c.tool); got != c.want {
			t.Errorf("AllowsMCPTool(%q, %q) = %v, want %v", c.service, c.tool, got, c.want)
		}
	}

	denyOnly := &Principal{DeniedMCPTools: []string{"semaphore:*"}}
	if denyOnly.AllowsMCPTool("semaphore", "list_tasks") || !denyOnly.AllowsMCPTool("netbox", "netbox_create_object") {
		t.Error("an empty allow list allows everything a deny entry does not match")
	}
	var anon *Principal
	if !anon.AllowsMCPTool("netbox", "anything") {
		t.Error("a nil principal (auth off) allows every tool")
	}
}

func TestToolPatternsAreValidatedAtLoad(t *testing.T) {
	env := map[string]string{"K": "sk-1"}
	for _, bad := range [][]string{{"netbox_get_objects"}, {":netbox_get_objects"}, {"netbox:"}} {
		_, err := NewManager([]KeySpec{{ID: "k", KeyEnv: "K", AllowedMCPTools: bad}}, nil, "", nil, func(k string) string { return env[k] })
		if err == nil {
			t.Errorf("allowed_mcp_tools %q: expected a load error", bad)
		}
		_, err = NewManager([]KeySpec{{ID: "k", KeyEnv: "K", DeniedMCPTools: bad}}, nil, "", nil, func(k string) string { return env[k] })
		if err == nil {
			t.Errorf("denied_mcp_tools %q: expected a load error", bad)
		}
	}
	mgr, err := NewManager([]KeySpec{{ID: "k", KeyEnv: "K", AllowedMCPTools: []string{"netbox:netbox_get_*"}, DeniedMCPTools: []string{"*:delete_*"}}}, nil, "", nil, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	p, err := mgr.Authenticate("sk-1")
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if !p.AllowsMCPTool("netbox", "netbox_get_objects") || p.AllowsMCPTool("netbox", "netbox_create_object") || p.AllowsMCPTool("netbox", "delete_x") {
		t.Fatalf("loaded key's tool lists not applied: %+v", p)
	}
}

func TestTokenGroupsMapToKeyPermissions(t *testing.T) {
	env := map[string]string{"K_AGENT": "sk-agent"}
	mgr, err := NewManager([]KeySpec{
		{ID: "agents", KeyEnv: "K_AGENT", AllowedModels: []string{"*"}},
		{ID: "netbox-reader", TokenOnly: true, AllowedModels: []string{"embed-*"}, AllowedMCPServices: []string{"netbox"}, AllowedMCPTools: []string{"netbox:netbox_get_*"}, RPMLimit: 1, Tags: map[string]string{"tier": "ro"}},
		{ID: "admins", TokenOnly: true, AllowedModels: []string{"*"}},
		{ID: "no-secret"}, // neither a secret nor token_only: dropped, as before
	}, nil, "", nil, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.ConfigureTokenGroups([]GroupKey{{Group: "x", KeyID: "no-secret"}}); err == nil {
		t.Fatal("mapping to a dropped key must fail")
	}
	if err := mgr.ConfigureTokenGroups([]GroupKey{{Group: "AI Admins", KeyID: "admins"}, {Group: "AI Readers", KeyID: "netbox-reader"}}); err != nil {
		t.Fatalf("ConfigureTokenGroups: %v", err)
	}

	// A token-only key has no secret, so no bearer value reaches it.
	if _, err := mgr.Authenticate(""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("empty bearer with anonymous off: %v", err)
	}

	p, err := mgr.AuthenticateGroups("netbox-bot", []string{"Staff", "AI Readers"})
	if err != nil {
		t.Fatalf("reader: %v", err)
	}
	if p.KeyID != "netbox-reader" || p.Tags["user"] != "netbox-bot" || p.Tags["auth"] != "token" || p.Tags["tier"] != "ro" {
		t.Fatalf("reader principal: %+v", p)
	}
	if !p.AllowsMCPTool("netbox", "netbox_get_objects") || p.AllowsMCPTool("netbox", "netbox_create_object") || p.AllowsModel("qwen-x") {
		t.Fatalf("reader permissions not applied: %+v", p)
	}
	// The key's rate limit applies to token callers too (rpm 1).
	if _, err := mgr.AuthenticateGroups("netbox-bot", []string{"AI Readers"}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("second request within the minute: %v", err)
	}
	// Mapping order decides: a user in both groups gets the first mapping.
	if p, err := mgr.AuthenticateGroups("ops", []string{"AI Readers", "AI Admins"}); err != nil || p.KeyID != "admins" {
		t.Fatalf("first mapping wins: p=%+v err=%v", p, err)
	}
	if _, err := mgr.AuthenticateGroups("stranger", []string{"Staff"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unmapped groups: %v", err)
	}
	// The key's own tags are not changed by a token caller.
	for _, k := range mgr.ListKeys() {
		if k.KeyID == "netbox-reader" && (k.Tags["user"] != "" || !k.TokenOnly) {
			t.Fatalf("listed key changed: %+v", k)
		}
	}
}
