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
