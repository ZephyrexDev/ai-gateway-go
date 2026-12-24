// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build postgres

package pgusage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

func TestRowMatchesCopyColumns(t *testing.T) {
	t.Parallel()
	got := row(usage.Record{Timestamp: time.Now(), KeyID: "k", Kind: "chat", Status: 200})
	if len(got) != len(copyColumns) {
		t.Fatalf("row has %d values for %d columns", len(got), len(copyColumns))
	}
	if got[5] != nil {
		t.Fatalf("empty tags must be NULL, got %#v", got[5])
	}
	tagged := row(usage.Record{Tags: map[string]string{"a": "b"}})
	if _, ok := tagged[5].(map[string]string); !ok {
		t.Fatalf("tags column = %#v, want the map", tagged[5])
	}
}

func TestRollupGroupsByUTCDayAndSortsKeys(t *testing.T) {
	t.Parallel()
	day1 := time.Date(2026, 12, 24, 23, 30, 0, 0, time.UTC)
	// 2026-12-25 00:30 in UTC, given in UTC-5, so it lands on the next UTC day.
	day2 := time.Date(2026, 12, 24, 19, 30, 0, 0, time.FixedZone("est", -5*3600))
	batch := []usage.Record{
		{Timestamp: day1, KeyID: "b", Client: "c", Kind: "chat", ModelOrService: "m", Status: 200, PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, LatencyMs: 7, CostUSD: 0.5, BillableUSD: 1},
		{Timestamp: day1, KeyID: "b", Client: "c", Kind: "chat", ModelOrService: "m", Status: 502, LatencyMs: 3},
		{Timestamp: day1, KeyID: "a", Client: "c", Kind: "mcp", ModelOrService: "nextcloud", Status: 200},
		{Timestamp: day2, KeyID: "a", Client: "c", Kind: "images", ModelOrService: "sdxl", Status: 200, ImageCount: 2},
	}
	gs := rollup(batch)
	if len(gs) != 3 {
		t.Fatalf("got %d groups, want 3: %+v", len(gs), gs)
	}
	cases := []struct {
		name               string
		g                  group
		day                time.Time
		key, kind          string
		requests, errors   int64
		total, images, lat int64
		billable           float64
	}{
		{"first day, key a", gs[0], time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), "a", "mcp", 1, 0, 0, 0, 0, 0},
		{"first day, key b", gs[1], time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), "b", "chat", 2, 1, 15, 0, 10, 1},
		{"next UTC day", gs[2], time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), "a", "images", 1, 0, 0, 2, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := tc.g
			if !g.day.Equal(tc.day) || g.keyID != tc.key || g.kind != tc.kind {
				t.Fatalf("group key = %v/%s/%s, want %v/%s/%s", g.day, g.keyID, g.kind, tc.day, tc.key, tc.kind)
			}
			if g.requests != tc.requests || g.errors != tc.errors || g.total != tc.total || g.images != tc.images || g.latency != tc.lat || g.billable != tc.billable {
				t.Fatalf("counters = %+v", g)
			}
		})
	}
	args := rollupArgs(gs)
	if len(args) != 15 {
		t.Fatalf("rollupArgs gives %d arrays, upsertSQL unnests 15", len(args))
	}
}

func TestBillingSQLWindow(t *testing.T) {
	t.Parallel()
	s := &Store{raw: `"usage_records"`}
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	cases := []struct {
		name     string
		client   string
		from, to time.Time
		where    string
		nargs    int
	}{
		{"open", "", time.Time{}, time.Time{}, `FROM "usage_records" GROUP`, 0},
		{"client only", "acme", time.Time{}, time.Time{}, "WHERE client = $1 GROUP", 1},
		{"window only", "", from, to, "WHERE ts >= $1 AND ts <= $2 GROUP", 2},
		{"client and from", "acme", from, time.Time{}, "WHERE client = $1 AND ts >= $2 GROUP", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q, args := s.billingSQL(tc.client, tc.from, tc.to)
			if len(args) != tc.nargs {
				t.Fatalf("args = %v, want %d", args, tc.nargs)
			}
			if !strings.Contains(strings.Join(strings.Fields(q), " "), tc.where) {
				t.Fatalf("query %q lacks %q", q, tc.where)
			}
		})
	}
}

func TestSpoolRoundTrip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "spool.jsonl")
	in := []usage.Record{{KeyID: "k1", Kind: "chat", Status: 200}, {KeyID: "k2", Kind: "mcp", Status: 500}}
	if err := appendSpool(path, in); err != nil {
		t.Fatalf("appendSpool: %v", err)
	}
	if err := appendSpool(path, in[:1]); err != nil {
		t.Fatalf("appendSpool again: %v", err)
	}
	var got []string
	if err := usage.ReplayJSONL(path, func(r usage.Record) { got = append(got, r.KeyID) }); err != nil {
		t.Fatalf("ReplayJSONL: %v", err)
	}
	if strings.Join(got, ",") != "k1,k2,k1" {
		t.Fatalf("spool holds %v", got)
	}
}

// TestPostgresIntegration runs against a real, disposable database named by
// AI_GATEWAY_PG_TEST_DSN; it creates and drops its own tables.
func TestPostgresIntegration(t *testing.T) {
	dsn := os.Getenv("AI_GATEWAY_PG_TEST_DSN")
	if dsn == "" {
		t.Skip("AI_GATEWAY_PG_TEST_DSN not set")
	}
	ctx := context.Background()
	table := fmt.Sprintf("usage_it_%d", time.Now().UnixNano())
	spool := filepath.Join(t.TempDir(), "spool.jsonl")
	open := func() *Store {
		s, err := Open(ctx, usage.PostgresOptions{DSN: dsn, Table: table, BatchSize: 2, FlushInterval: 20 * time.Millisecond, SpoolPath: spool})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return s
	}
	s := open()
	t.Cleanup(func() {
		c := open()
		_, _ = c.pool.Exec(ctx, "DROP TABLE IF EXISTS "+c.raw+", "+c.daily)
		_ = c.Close()
	})

	now := time.Now().UTC()
	tr, err := usage.NewTrackerWithBackend(ctx, s, nil, nil)
	if err != nil {
		t.Fatalf("NewTrackerWithBackend: %v", err)
	}
	tr.Record(usage.Record{Timestamp: now, KeyID: "agent-1", Client: "zephyrex", Kind: "chat", ModelOrService: "qwen", Status: 200, PromptTokens: 100, CompletionTokens: 50, BillableUSD: 0.25})
	tr.Record(usage.Record{Timestamp: now, KeyID: "agent-1", Client: "zephyrex", Kind: "mcp", ModelOrService: "nextcloud", Status: 200})
	tr.Record(usage.Record{Timestamp: now, KeyID: "agent-2", Kind: "chat", ModelOrService: "qwen", Status: 503})
	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// A second tracker seeds from the rollup, not from replayed records.
	s2 := open()
	tr2, err := usage.NewTrackerWithBackend(ctx, s2, nil, nil)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = tr2.Close() }()
	snap := tr2.Snapshot("", "", "")
	if snap.Total.Requests != 3 || snap.Total.Errors != 1 || snap.Total.TotalTokens != 150 || snap.Total.MCPCalls != 1 {
		t.Fatalf("seeded total = %+v", snap.Total)
	}
	if snap.ByKey["agent-1"].Requests != 2 || snap.ByModel["qwen"].Requests != 2 {
		t.Fatalf("seeded buckets = %+v / %+v", snap.ByKey, snap.ByModel)
	}
	spend, err := tr2.CustomerCycleSpendTotals(ctx, now)
	if err != nil || spend["zephyrex"] != 0.25 {
		t.Fatalf("cycle spend = %v, %v", spend, err)
	}
	rep, err := tr2.BillingReport(ctx, "zephyrex", now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("BillingReport: %v", err)
	}
	if rep.TotalRequests != 2 || rep.TotalMCPCalls != 1 || rep.TotalBillableUSD != 0.25 || len(rep.Items) != 2 {
		t.Fatalf("report = %+v", rep)
	}
}
