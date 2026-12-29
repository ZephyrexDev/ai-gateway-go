// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ZephyrexDev/ai-gateway-go/internal/auth"
	"github.com/ZephyrexDev/ai-gateway-go/internal/config"
)

type fakeInvoker struct {
	tools map[string][]ToolDef
	calls []struct {
		url  string
		tool string
		args map[string]any
	}
}

func (f *fakeInvoker) ListTools(_ context.Context, site config.MCPSiteConfig) ([]ToolDef, error) {
	return f.tools[site.URL], nil
}

func (f *fakeInvoker) CallTool(_ context.Context, site config.MCPSiteConfig, toolName string, args map[string]any) ([]string, error) {
	f.calls = append(f.calls, struct {
		url  string
		tool string
		args map[string]any
	}{site.URL, toolName, args})
	return []string{`[{"ok":true,"url":"` + site.URL + `"}]`}, nil
}

func testMCPConfig(t *testing.T) *config.GatewayConfig {
	t.Helper()
	raw := `{
		"server": {"default_toon": true},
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
						"globex": {"url": "http://globex/mcp"}
					}
				},
				"nextcloud": {
					"default_client": "zephyrex",
					"disabled_prefixes": ["nc_shopping_list_"],
					"clients": {
						"zephyrex": {"url": "http://nc-z/mcp"},
						"globex": {"url": "http://nc-globex/mcp"}
					}
				},
				"erpnext": {
					"url": "http://erp/mcp",
					"toon": false
				}
			},
			"mapped_tools": {
				"kanban_comment": {
					"description": "Comment on card or task",
					"default_target": "zephyrex",
					"routes": {
						"zephyrex": {
							"service": "nextcloud",
							"target": "zephyrex",
							"upstream_tool": "deck_create_card_comment",
							"arg_map": {"body": "message"}
						},
						"erp": {
							"service": "erpnext",
							"upstream_tool": "add_comment",
							"arg_map": {"card_id": "reference_name", "body": "content"},
							"defaults": {"reference_doctype": "Task"}
						}
					}
				}
			}
		}
	}`
	cfg, err := config.Parse([]byte(raw), t.TempDir())
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

func TestClientSiteRoutingFilteringAndMappedTools(t *testing.T) {
	cfg := testMCPConfig(t)
	fake := &fakeInvoker{
		tools: map[string][]ToolDef{
			"http://house/mcp": {
				{Name: "get_interfaces", Description: "List interfaces", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}},
			},
			"http://nc-z/mcp": {
				{Name: "deck_get_boards", Description: "Boards", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}},
				{Name: "nc_shopping_list_get_lists", Description: "Shop", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}},
			},
			"http://erp/mcp": {
				{Name: "add_comment", Description: "ERP comment", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}},
			},
		},
	}
	router := NewRouter(cfg.MCP, cfg.DefaultToon(), fake, nil)

	// Filtering hides nc_shopping_list_*, keeps deck_get_boards, injects target enum.
	ncTools, err := router.ListServiceTools(context.Background(), "nextcloud")
	if err != nil || len(ncTools) != 1 || ncTools[0].Name != "deck_get_boards" {
		t.Fatalf("unexpected ncTools: %+v, err=%v", ncTools, err)
	}

	// Default target -> zephyrex.house, explicit -> zephyrex.shop, bare client -> globex.
	res, err := router.CallServiceTool(context.Background(), "opnsense", "get_interfaces", map[string]any{})
	if err != nil || !strings.Contains(res[0], "[1]{ok,url}:") {
		t.Fatalf("house call: res=%v err=%v", res, err)
	}
	if fake.calls[len(fake.calls)-1].url != "http://house/mcp" {
		t.Fatalf("expected house, got %+v", fake.calls[len(fake.calls)-1])
	}

	_, err = router.CallServiceTool(context.Background(), "opnsense", "get_interfaces", map[string]any{"target": "zephyrex.shop"})
	if err != nil || fake.calls[len(fake.calls)-1].url != "http://shop/mcp" {
		t.Fatalf("expected shop, got %+v err=%v", fake.calls[len(fake.calls)-1], err)
	}

	_, err = router.CallServiceTool(context.Background(), "opnsense", "get_interfaces", map[string]any{"target": "globex"})
	if err != nil || fake.calls[len(fake.calls)-1].url != "http://globex/mcp" {
		t.Fatalf("expected globex, got %+v err=%v", fake.calls[len(fake.calls)-1], err)
	}

	// Cross-service mapped tool routes to Nextcloud Deck or ERPNext with translated args.
	_, err = router.CallAnyTool(context.Background(), "kanban_comment", map[string]any{"card_id": 632, "body": "Shipped"})
	if err != nil {
		t.Fatalf("mapped nc call: %v", err)
	}
	last := fake.calls[len(fake.calls)-1]
	if last.url != "http://nc-z/mcp" || last.tool != "deck_create_card_comment" || last.args["message"] != "Shipped" {
		t.Fatalf("unexpected mapped nc call: %+v", last)
	}

	erpRes, err := router.CallAnyTool(context.Background(), "kanban_comment", map[string]any{"target": "erp", "card_id": "TASK-1", "body": "Done"})
	if err != nil {
		t.Fatalf("mapped erp call: %v", err)
	}
	last = fake.calls[len(fake.calls)-1]
	if last.url != "http://erp/mcp" || last.tool != "add_comment" || last.args["reference_name"] != "TASK-1" || last.args["reference_doctype"] != "Task" {
		t.Fatalf("unexpected mapped erp call: %+v", last)
	}
	if !strings.HasPrefix(erpRes[0], "[{") {
		t.Fatalf("expected raw JSON when erpnext toon=false, got %s", erpRes[0])
	}
}

func TestStreamableHTTPHandlerRoundTrip(t *testing.T) {
	cfg := testMCPConfig(t)
	fake := &fakeInvoker{
		tools: map[string][]ToolDef{
			"http://house/mcp": {{Name: "get_interfaces", Description: "Interfaces", InputSchema: map[string]any{}}},
		},
	}
	h := NewHandler("ai-gateway-opnsense", NewRouter(cfg.MCP, true, fake, nil), "opnsense")

	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/opnsense/mcp", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "zephyrex.shop") {
		t.Fatalf("expected target enum in tools/list: %s", rec.Body.String())
	}
}

func TestMCPTargetACLEnforcement(t *testing.T) {
	cfg := testMCPConfig(t)
	fake := &fakeInvoker{}
	router := NewRouter(cfg.MCP, true, fake, nil)

	ctx := auth.WithPrincipal(context.Background(), &auth.Principal{
		KeyID:              "zeph-only",
		AllowedMCPServices: []string{"opnsense"},
		AllowedMCPTargets:  []string{"zephyrex", "zephyrex.*"},
	})
	if _, err := router.CallServiceTool(ctx, "opnsense", "get_interfaces", map[string]any{"target": "zephyrex.shop"}); err != nil {
		t.Fatalf("allowed target failed: %v", err)
	}
	if _, err := router.CallServiceTool(ctx, "opnsense", "get_interfaces", map[string]any{"target": "globex"}); err == nil {
		t.Fatal("expected globex target to be forbidden for zephyrex-only key")
	}
}

func TestMCPToolACLEnforcementAndListing(t *testing.T) {
	cfg := testMCPConfig(t)
	fake := &fakeInvoker{
		tools: map[string][]ToolDef{
			"http://house/mcp": {
				{Name: "get_interfaces", InputSchema: map[string]any{}},
				{Name: "set_rule", InputSchema: map[string]any{}},
			},
			"http://nc-z/mcp": {
				{Name: "deck_get_boards", InputSchema: map[string]any{}},
				{Name: "deck_create_card_comment", InputSchema: map[string]any{}},
			},
			"http://erp/mcp": {{Name: "add_comment", InputSchema: map[string]any{}}},
		},
	}
	router := NewRouter(cfg.MCP, true, fake, nil)

	// A read-only key: opnsense get_* and nextcloud deck_get_*; erpnext not permitted at all.
	ctx := auth.WithPrincipal(context.Background(), &auth.Principal{
		KeyID:              "read-only",
		AllowedMCPServices: []string{"opnsense", "nextcloud"},
		AllowedMCPTools:    []string{"opnsense:get_*", "nextcloud:deck_get_*"},
	})

	if _, err := router.CallServiceTool(ctx, "opnsense", "get_interfaces", map[string]any{}); err != nil {
		t.Fatalf("permitted read tool failed: %v", err)
	}
	calls := len(fake.calls)
	_, err := router.CallServiceTool(ctx, "opnsense", "set_rule", map[string]any{})
	if !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("write tool: want ErrForbidden, got %v", err)
	}
	if len(fake.calls) != calls {
		t.Fatal("a refused tool must never reach the upstream")
	}

	// tools/list shows only what the key may call; the cache stays complete for others.
	listed, err := router.ListAllTools(ctx)
	if err != nil {
		t.Fatalf("ListAllTools: %v", err)
	}
	var names []string
	for _, tl := range listed {
		names = append(names, tl.Name)
	}
	if got := strings.Join(names, ","); got != "deck_get_boards,get_interfaces" {
		t.Fatalf("read-only key lists %q, want deck_get_boards,get_interfaces (no writes, no mapped write, no erpnext)", got)
	}
	open, err := router.ListAllTools(context.Background())
	if err != nil || len(open) != 6 {
		t.Fatalf("an unrestricted caller still lists all 6 tools (1 mapped + 5): %d, err=%v", len(open), err)
	}

	// The mapped tool runs deck_create_card_comment upstream, so the read-only key may not call it.
	if _, err := router.CallAnyTool(ctx, "kanban_comment", map[string]any{"card_id": 1, "body": "x"}); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("mapped write: want ErrForbidden, got %v", err)
	}

	// A key that may write comments sees and calls the mapped tool.
	writer := auth.WithPrincipal(context.Background(), &auth.Principal{
		KeyID:           "commenter",
		AllowedMCPTools: []string{"nextcloud:deck_create_card_comment"},
	})
	mapped := router.ListMappedTools(writer)
	if len(mapped) != 1 || mapped[0].Name != "kanban_comment" {
		t.Fatalf("commenter should see kanban_comment: %+v", mapped)
	}
	if _, err := router.CallAnyTool(writer, "kanban_comment", map[string]any{"card_id": 1, "body": "x"}); err != nil {
		t.Fatalf("commenter mapped call: %v", err)
	}
}
