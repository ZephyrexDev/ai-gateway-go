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
