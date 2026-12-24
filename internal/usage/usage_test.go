// SPDX-License-Identifier: AGPL-3.0-or-later

package usage

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/billing"
)

func TestTrackerPersistenceReplayAndPrometheus(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "usage.jsonl")
	var notified int64
	tr, err := NewTracker(logPath, nil, func(_, _ string, total int64, _ float64) { notified += total })
	if err != nil {
		t.Fatalf("NewTracker: %v", err)
	}
	tr.Record(Record{
		KeyID:            "agent-1",
		Client:           "zephyrex",
		Kind:             "chat",
		ModelOrService:   "qwen-72gb",
		Status:           200,
		LatencyMs:        42,
		PromptTokens:     100,
		CompletionTokens: 50,
	})
	tr.Record(Record{
		KeyID:          "agent-1",
		Client:         "zephyrex",
		Kind:           "mcp",
		ModelOrService: "nextcloud",
		ToolName:       "deck_get_boards",
		Target:         "zephyrex.main",
		Status:         200,
	})
	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if notified != 150 {
		t.Fatalf("notified=%d want 150", notified)
	}

	// Re-open tracker and verify replay restores totals.
	tr2, err := NewTracker(logPath, nil, nil)
	if err != nil {
		t.Fatalf("replay NewTracker: %v", err)
	}
	defer func() { _ = tr2.Close() }()

	snap := tr2.Snapshot("", "", "")
	if snap.Total.Requests != 2 || snap.Total.TotalTokens != 150 || snap.Total.MCPCalls != 1 {
		t.Fatalf("unexpected replayed snapshot: %+v", snap.Total)
	}
	if tr2.KeyTokenTotals()["agent-1"] != 150 {
		t.Fatalf("KeyTokenTotals=%v", tr2.KeyTokenTotals())
	}
	prom := tr2.RenderPrometheus()
	if !strings.Contains(prom, `ai_gateway_tokens_total{key_id="agent-1",type="prompt"} 100`) {
		t.Fatalf("unexpected prometheus:\n%s", prom)
	}
}

func TestOpenPostgresWithoutTheBuildTag(t *testing.T) {
	if PostgresAvailable() {
		t.Skip("binary built with -tags postgres")
	}
	if _, err := OpenPostgres(context.Background(), PostgresOptions{DSN: "postgres://x"}); !errors.Is(err, ErrPostgresNotBuilt) {
		t.Fatalf("OpenPostgres error = %v, want ErrPostgresNotBuilt", err)
	}
}

func TestReportFromItemsTotalsAndOrder(t *testing.T) {
	t.Parallel()
	items := []billing.LineItem{
		{Client: "b", KeyID: "k", Kind: "chat", ModelOrService: "m", Requests: 2, TotalTokens: 30, CostUSD: 0.1, BillableUSD: 0.3},
		{Client: "a", KeyID: "k", Kind: "mcp", ModelOrService: "nc", Requests: 1, MCPCalls: 1, Images: 0},
		{Client: "a", KeyID: "k", Kind: "images", ModelOrService: "sdxl", Requests: 1, Images: 2, CostUSD: 0.2, BillableUSD: 0.5},
	}
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rep := reportFromItems("", from, time.Time{}, items)
	cases := []struct {
		name      string
		got, want any
	}{
		{"requests", rep.TotalRequests, int64(4)},
		{"tokens", rep.TotalTokens, int64(30)},
		{"images", rep.TotalImages, int64(2)},
		{"mcp", rep.TotalMCPCalls, int64(1)},
		{"cost", rep.TotalCostUSD, 0.3},
		{"billable", rep.TotalBillableUSD, 0.8},
		{"margin", rep.TotalMarginUSD, 0.5},
		{"from", rep.From, "2026-12-01T00:00:00Z"},
		{"to open", rep.To, ""},
		{"first item", rep.Items[0].ModelOrService, "nc"},
		{"last item", rep.Items[2].Client, "b"},
		{"item margin", rep.Items[2].MarginUSD, 0.2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("%s = %v, want %v", tc.name, tc.got, tc.want)
			}
		})
	}
	if empty := reportFromItems("x", time.Time{}, time.Time{}, nil); empty.Items == nil {
		t.Fatal("an empty report must carry an empty items list, not null")
	}
}

// staticQuerier is a Querier backend with fixed answers, standing in for
// Postgres to test how the tracker composes them (the store's SQL has its own
// integration test in pgusage).
type staticQuerier struct {
	appended []Record
	days     []DaySpend
}

func (q *staticQuerier) Append(r Record) error { q.appended = append(q.appended, r); return nil }
func (q *staticQuerier) Close() error          { return nil }
func (q *staticQuerier) Totals(context.Context) (Totals, error) {
	b := Bucket{Requests: 5, TotalTokens: 500, BillableUSD: 2}
	return Totals{Total: b, ByKey: map[string]Bucket{"k": b}, ByClient: map[string]Bucket{"acme": b}, ByModel: map[string]Bucket{"m": b}}, nil
}
func (q *staticQuerier) DailySpend(context.Context, time.Time) ([]DaySpend, error) {
	return q.days, nil
}
func (q *staticQuerier) BillingItems(context.Context, string, time.Time, time.Time) ([]billing.LineItem, error) {
	return nil, nil
}

func TestTrackerOverQuerierSeedsAndDoesNotRetain(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	q := &staticQuerier{days: []DaySpend{
		{Client: "acme", Day: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), BillableUSD: 1},
		{Client: "acme", Day: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), BillableUSD: 4}, // before the cycle
		{Client: "", Day: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), BillableUSD: 9},      // no client
	}}
	tr, err := NewTrackerWithBackend(context.Background(), q, nil, nil)
	if err != nil {
		t.Fatalf("NewTrackerWithBackend: %v", err)
	}
	if got := tr.KeyTokenTotals()["k"]; got != 500 {
		t.Fatalf("seeded key tokens = %d", got)
	}
	tr.Record(Record{KeyID: "k", Kind: "chat", Status: 200, PromptTokens: 1, CompletionTokens: 1})
	if len(tr.records) != 0 || len(q.appended) != 1 {
		t.Fatalf("retained %d records, appended %d", len(tr.records), len(q.appended))
	}
	if got := tr.KeyTokenTotals()["k"]; got != 502 {
		t.Fatalf("running key tokens = %d", got)
	}
	spend, err := tr.CustomerCycleSpendTotals(context.Background(), now)
	if err != nil || len(spend) != 1 || spend["acme"] != 1 {
		t.Fatalf("cycle spend = %v, %v", spend, err)
	}
	rep, err := tr.BillingReport(context.Background(), "", time.Time{}, time.Time{})
	if err != nil || rep.Items == nil {
		t.Fatalf("report = %+v, %v", rep, err)
	}
	if !strings.Contains(tr.RenderPrometheus(), "ai_gateway_usage_persist_errors_total 0") {
		t.Fatal("metrics lack the persist error counter")
	}
}
