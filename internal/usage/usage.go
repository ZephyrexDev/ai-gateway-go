// SPDX-License-Identifier: AGPL-3.0-or-later

// Package usage tracks per-key, per-client, and per-model token, image, MCP,
// cost, and billable USD usage with durable append-only JSONL persistence,
// invoice-ready billing reports, and Prometheus /metrics output.
//
// Records persist through a Backend: the default JSONL ledger (replayed into
// memory at start) or, in binaries built with -tags postgres, a Postgres
// store that answers reports itself so memory holds only running totals.
package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/billing"
)

// Record represents one completed gateway call.
type Record struct {
	Timestamp        time.Time         `json:"ts"`
	RequestID        string            `json:"request_id,omitempty"`
	KeyID            string            `json:"key_id"`
	Client           string            `json:"client,omitempty"`
	Team             string            `json:"team,omitempty"`
	Tags             map[string]string `json:"tags,omitempty"`
	Kind             string            `json:"kind"` // chat, embeddings, images, systemone, mcp
	ModelOrService   string            `json:"model_or_service"`
	ToolName         string            `json:"tool_name,omitempty"`
	Target           string            `json:"target,omitempty"`
	UpstreamURL      string            `json:"upstream_url,omitempty"`
	Status           int               `json:"status"`
	LatencyMs        int64             `json:"latency_ms"`
	PromptTokens     int64             `json:"prompt_tokens,omitempty"`
	CachedTokens     int64             `json:"cached_tokens,omitempty"`
	CompletionTokens int64             `json:"completion_tokens,omitempty"`
	TotalTokens      int64             `json:"total_tokens,omitempty"`
	ImageCount       int64             `json:"image_count,omitempty"`
	CostUSD          float64           `json:"cost_usd,omitempty"`
	BillableUSD      float64           `json:"billable_usd,omitempty"`
}

// Bucket aggregates counters for one dimension (key, client, or model).
type Bucket struct {
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	Images           int64   `json:"images"`
	MCPCalls         int64   `json:"mcp_calls"`
	TotalLatencyMs   int64   `json:"total_latency_ms"`
	CostUSD          float64 `json:"cost_usd"`
	BillableUSD      float64 `json:"billable_usd"`
}

func (b *Bucket) add(r Record) {
	b.Requests++
	if r.Status >= 400 {
		b.Errors++
	}
	b.PromptTokens += r.PromptTokens
	b.CompletionTokens += r.CompletionTokens
	b.TotalTokens += r.TotalTokens
	b.Images += r.ImageCount
	if r.Kind == "mcp" {
		b.MCPCalls++
	}
	b.TotalLatencyMs += r.LatencyMs
	b.CostUSD = roundUSD(b.CostUSD + r.CostUSD)
	b.BillableUSD = roundUSD(b.BillableUSD + r.BillableUSD)
}

// Merge adds another bucket's counters into b.
func (b *Bucket) Merge(o Bucket) {
	b.Requests += o.Requests
	b.Errors += o.Errors
	b.PromptTokens += o.PromptTokens
	b.CompletionTokens += o.CompletionTokens
	b.TotalTokens += o.TotalTokens
	b.Images += o.Images
	b.MCPCalls += o.MCPCalls
	b.TotalLatencyMs += o.TotalLatencyMs
	b.CostUSD = roundUSD(b.CostUSD + o.CostUSD)
	b.BillableUSD = roundUSD(b.BillableUSD + o.BillableUSD)
}

func roundUSD(v float64) float64 {
	return math.Round(v*1e8) / 1e8
}

// Snapshot is returned by GET /admin/usage.
type Snapshot struct {
	Total    Bucket            `json:"total"`
	ByKey    map[string]Bucket `json:"by_key"`
	ByClient map[string]Bucket `json:"by_client"`
	ByModel  map[string]Bucket `json:"by_model"`
}

// Hook is notified whenever a call completes with token/spend totals.
type Hook func(keyID, clientID string, totalTokens int64, billableUSD float64)

// queryTimeout bounds one aggregate query against a Querier backend.
const queryTimeout = 30 * time.Second

// Tracker records usage in memory and persists it through an optional Backend.
type Tracker struct {
	mu      sync.Mutex
	backend Backend
	querier Querier // non-nil: records are not retained; reports query the backend
	calc    *billing.Calculator
	records []Record
	total   Bucket
	byKey   map[string]Bucket
	byCli   map[string]Bucket
	byModel map[string]Bucket
	onUsage Hook

	persistErrors int64 // records the backend refused
}

// NewTracker creates a Tracker, replaying any existing JSONL ledger at logPath
// (no persistence when logPath is empty).
func NewTracker(logPath string, calc *billing.Calculator, onUsage Hook) (*Tracker, error) {
	var b Backend
	if logPath != "" {
		j, err := OpenJSONL(logPath)
		if err != nil {
			return nil, err
		}
		b = j
	}
	return NewTrackerWithBackend(context.Background(), b, calc, onUsage)
}

// NewTrackerWithBackend creates a Tracker over b (nil: memory only). A Replayer
// backend is replayed into memory; a Querier backend seeds the running totals
// and answers reports itself. On error the backend is closed.
func NewTrackerWithBackend(ctx context.Context, b Backend, calc *billing.Calculator, onUsage Hook) (*Tracker, error) {
	t := &Tracker{
		backend: b,
		calc:    calc,
		byKey:   make(map[string]Bucket),
		byCli:   make(map[string]Bucket),
		byModel: make(map[string]Bucket),
		onUsage: onUsage,
	}
	if q, ok := b.(Querier); ok {
		t.querier = q
		qctx, cancel := context.WithTimeout(ctx, queryTimeout)
		defer cancel()
		tot, err := q.Totals(qctx)
		if err != nil {
			_ = b.Close() // the seed error is the one worth reporting
			return nil, fmt.Errorf("seed usage totals: %w", err)
		}
		t.total = tot.Total
		for k, v := range tot.ByKey {
			t.byKey[k] = v
		}
		for k, v := range tot.ByClient {
			t.byCli[k] = v
		}
		for k, v := range tot.ByModel {
			t.byModel[k] = v
		}
		return t, nil
	}
	if r, ok := b.(Replayer); ok {
		if err := r.Replay(t.ingestLocked); err != nil {
			_ = b.Close() // the replay error is the one worth reporting
			return nil, fmt.Errorf("replay usage ledger: %w", err)
		}
	}
	return t, nil
}

func (t *Tracker) ingestLocked(r Record) {
	if r.KeyID == "" {
		r.KeyID = "anonymous"
	}
	if r.TotalTokens == 0 && (r.PromptTokens > 0 || r.CompletionTokens > 0) {
		r.TotalTokens = r.PromptTokens + r.CompletionTokens
	}
	if t.querier == nil {
		t.records = append(t.records, r)
	}
	t.total.add(r)

	kb := t.byKey[r.KeyID]
	kb.add(r)
	t.byKey[r.KeyID] = kb

	if r.Client != "" {
		cb := t.byCli[r.Client]
		cb.add(r)
		t.byCli[r.Client] = cb
	}
	if r.ModelOrService != "" {
		mb := t.byModel[r.ModelOrService]
		mb.add(r)
		t.byModel[r.ModelOrService] = mb
	}
}

// Record prices r (if CostUSD/BillableUSD are unset), stores it, persists it
// through the backend, and notifies budget hooks. Returns the computed billing.Charge.
func (t *Tracker) Record(r Record) billing.Charge {
	if r.Timestamp.IsZero() {
		r.Timestamp = time.Now().UTC()
	}
	if r.KeyID == "" {
		r.KeyID = "anonymous"
	}
	if r.TotalTokens == 0 && (r.PromptTokens > 0 || r.CompletionTokens > 0) {
		r.TotalTokens = r.PromptTokens + r.CompletionTokens
	}
	if t.calc != nil && r.CostUSD == 0 && r.BillableUSD == 0 && r.Status < 400 {
		ch := t.calc.Compute(r.Client, r.Kind, r.ModelOrService, r.PromptTokens, r.CompletionTokens, r.CachedTokens, r.ImageCount)
		r.CostUSD = ch.CostUSD
		r.BillableUSD = ch.BillableUSD
	}

	t.mu.Lock()
	t.ingestLocked(r)
	cb := t.onUsage
	be := t.backend
	t.mu.Unlock()

	if be != nil {
		if err := be.Append(r); err != nil {
			t.mu.Lock()
			t.persistErrors++
			t.mu.Unlock()
		}
	}

	if cb != nil && (r.TotalTokens > 0 || r.BillableUSD > 0) {
		cb(r.KeyID, r.Client, r.TotalTokens, r.BillableUSD)
	}
	return billing.Charge{CostUSD: r.CostUSD, BillableUSD: r.BillableUSD}
}

// KeyTokenTotals returns cumulative total_tokens per key.
func (t *Tracker) KeyTokenTotals() map[string]int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]int64, len(t.byKey))
	for k, b := range t.byKey {
		out[k] = b.TotalTokens
	}
	return out
}

// KeySpendTotals returns cumulative billable_usd per key.
func (t *Tracker) KeySpendTotals() map[string]float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]float64, len(t.byKey))
	for k, b := range t.byKey {
		out[k] = b.BillableUSD
	}
	return out
}

// CustomerCycleSpendTotals returns billable_usd per customer within each customer's
// current monthly billing cycle.
func (t *Tracker) CustomerCycleSpendTotals(ctx context.Context, now time.Time) (map[string]float64, error) {
	out := make(map[string]float64)
	if t.querier != nil {
		// A cycle starts at most 31 days back (CycleStart clamps the day to 1..28).
		since := billing.CycleStart(now, 28).AddDate(0, -1, 0)
		qctx, cancel := context.WithTimeout(ctx, queryTimeout)
		defer cancel()
		days, err := t.querier.DailySpend(qctx, since)
		if err != nil {
			return nil, fmt.Errorf("query cycle spend: %w", err)
		}
		for _, d := range days {
			if d.Client == "" || d.BillableUSD <= 0 {
				continue
			}
			if !d.Day.Before(billing.CycleStart(now, t.cycleDay(d.Client))) {
				out[d.Client] = roundUSD(out[d.Client] + d.BillableUSD)
			}
		}
		return out, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.records {
		if r.Client == "" || r.BillableUSD <= 0 {
			continue
		}
		start := billing.CycleStart(now, t.cycleDay(r.Client))
		if !r.Timestamp.Before(start) {
			out[r.Client] = roundUSD(out[r.Client] + r.BillableUSD)
		}
	}
	return out, nil
}

func (t *Tracker) cycleDay(client string) int {
	if t.calc != nil {
		if c, ok := t.calc.Customer(client); ok {
			return c.BillingCycleDay
		}
	}
	return 1
}

// BillingReport aggregates an invoice-ready billing.Report filtered by optional
// client and [from, to] UTC time window.
func (t *Tracker) BillingReport(ctx context.Context, clientFilter string, from, to time.Time) (billing.Report, error) {
	if t.querier != nil {
		qctx, cancel := context.WithTimeout(ctx, queryTimeout)
		defer cancel()
		items, err := t.querier.BillingItems(qctx, clientFilter, from, to)
		if err != nil {
			return billing.Report{}, fmt.Errorf("query billing items: %w", err)
		}
		return reportFromItems(clientFilter, from, to, items), nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	type groupKey struct {
		client, keyID, team, kind, model string
	}
	groups := make(map[groupKey]*billing.LineItem)
	rep := billing.Report{ClientFilter: clientFilter}
	if !from.IsZero() {
		rep.From = from.UTC().Format(time.RFC3339)
	}
	if !to.IsZero() {
		rep.To = to.UTC().Format(time.RFC3339)
	}

	for _, r := range t.records {
		if clientFilter != "" && r.Client != clientFilter {
			continue
		}
		if !from.IsZero() && r.Timestamp.Before(from) {
			continue
		}
		if !to.IsZero() && r.Timestamp.After(to) {
			continue
		}
		gk := groupKey{
			client: r.Client,
			keyID:  r.KeyID,
			team:   r.Team,
			kind:   r.Kind,
			model:  r.ModelOrService,
		}
		it, ok := groups[gk]
		if !ok {
			it = &billing.LineItem{
				Client:         r.Client,
				KeyID:          r.KeyID,
				Team:           r.Team,
				Kind:           r.Kind,
				ModelOrService: r.ModelOrService,
			}
			groups[gk] = it
		}
		it.Requests++
		if r.Status >= 400 {
			it.Errors++
		}
		it.PromptTokens += r.PromptTokens
		it.CompletionTokens += r.CompletionTokens
		it.TotalTokens += r.TotalTokens
		it.Images += r.ImageCount
		if r.Kind == "mcp" {
			it.MCPCalls++
		}
		it.CostUSD = roundUSD(it.CostUSD + r.CostUSD)
		it.BillableUSD = roundUSD(it.BillableUSD + r.BillableUSD)
		it.MarginUSD = roundUSD(it.BillableUSD - it.CostUSD)

		rep.TotalRequests++
		rep.TotalTokens += r.TotalTokens
		rep.TotalImages += r.ImageCount
		if r.Kind == "mcp" {
			rep.TotalMCPCalls++
		}
		rep.TotalCostUSD = roundUSD(rep.TotalCostUSD + r.CostUSD)
		rep.TotalBillableUSD = roundUSD(rep.TotalBillableUSD + r.BillableUSD)
	}
	rep.TotalMarginUSD = roundUSD(rep.TotalBillableUSD - rep.TotalCostUSD)

	items := make([]billing.LineItem, 0, len(groups))
	for _, it := range groups {
		items = append(items, *it)
	}
	sortItems(items)
	rep.Items = items
	return rep, nil
}

// reportFromItems builds a Report from line items a Querier aggregated.
func reportFromItems(clientFilter string, from, to time.Time, items []billing.LineItem) billing.Report {
	rep := billing.Report{ClientFilter: clientFilter}
	if !from.IsZero() {
		rep.From = from.UTC().Format(time.RFC3339)
	}
	if !to.IsZero() {
		rep.To = to.UTC().Format(time.RFC3339)
	}
	for i := range items {
		it := &items[i]
		it.CostUSD = roundUSD(it.CostUSD)
		it.BillableUSD = roundUSD(it.BillableUSD)
		it.MarginUSD = roundUSD(it.BillableUSD - it.CostUSD)
		rep.TotalRequests += it.Requests
		rep.TotalTokens += it.TotalTokens
		rep.TotalImages += it.Images
		rep.TotalMCPCalls += it.MCPCalls
		rep.TotalCostUSD = roundUSD(rep.TotalCostUSD + it.CostUSD)
		rep.TotalBillableUSD = roundUSD(rep.TotalBillableUSD + it.BillableUSD)
	}
	rep.TotalMarginUSD = roundUSD(rep.TotalBillableUSD - rep.TotalCostUSD)
	if items == nil {
		items = []billing.LineItem{}
	}
	sortItems(items)
	rep.Items = items
	return rep
}

func sortItems(items []billing.LineItem) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Client != items[j].Client {
			return items[i].Client < items[j].Client
		}
		if items[i].KeyID != items[j].KeyID {
			return items[i].KeyID < items[j].KeyID
		}
		return items[i].ModelOrService < items[j].ModelOrService
	})
}

// Snapshot returns current aggregated counters (optionally filtered by key/client/model).
func (t *Tracker) Snapshot(keyFilter, clientFilter, modelFilter string) Snapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	snap := Snapshot{
		Total:    t.total,
		ByKey:    make(map[string]Bucket, len(t.byKey)),
		ByClient: make(map[string]Bucket, len(t.byCli)),
		ByModel:  make(map[string]Bucket, len(t.byModel)),
	}
	for k, b := range t.byKey {
		if keyFilter == "" || k == keyFilter {
			snap.ByKey[k] = b
		}
	}
	for k, b := range t.byCli {
		if clientFilter == "" || k == clientFilter {
			snap.ByClient[k] = b
		}
	}
	for k, b := range t.byModel {
		if modelFilter == "" || k == modelFilter {
			snap.ByModel[k] = b
		}
	}
	return snap
}

// RenderPrometheus formats current usage metrics in Prometheus text exposition format.
func (t *Tracker) RenderPrometheus() string {
	snap := t.Snapshot("", "", "")
	var b strings.Builder
	b.WriteString("# TYPE ai_gateway_requests_total counter\n")
	keys := make([]string, 0, len(snap.ByKey))
	for k := range snap.ByKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		bk := snap.ByKey[k]
		fmt.Fprintf(&b, "ai_gateway_requests_total{key_id=%q} %d\n", k, bk.Requests)
		fmt.Fprintf(&b, "ai_gateway_errors_total{key_id=%q} %d\n", k, bk.Errors)
		fmt.Fprintf(&b, "ai_gateway_tokens_total{key_id=%q,type=\"prompt\"} %d\n", k, bk.PromptTokens)
		fmt.Fprintf(&b, "ai_gateway_tokens_total{key_id=%q,type=\"completion\"} %d\n", k, bk.CompletionTokens)
		fmt.Fprintf(&b, "ai_gateway_images_total{key_id=%q} %d\n", k, bk.Images)
		fmt.Fprintf(&b, "ai_gateway_mcp_calls_total{key_id=%q} %d\n", k, bk.MCPCalls)
		fmt.Fprintf(&b, "ai_gateway_cost_usd_total{key_id=%q} %.6f\n", k, bk.CostUSD)
		fmt.Fprintf(&b, "ai_gateway_billable_usd_total{key_id=%q} %.6f\n", k, bk.BillableUSD)
	}
	t.mu.Lock()
	perr := t.persistErrors
	be := t.backend
	t.mu.Unlock()
	b.WriteString("# TYPE ai_gateway_usage_persist_errors_total counter\n")
	fmt.Fprintf(&b, "ai_gateway_usage_persist_errors_total %d\n", perr)
	if mw, ok := be.(MetricsWriter); ok {
		mw.WritePrometheus(&b)
	}
	return b.String()
}

// Close flushes and closes the backend, if any.
func (t *Tracker) Close() error {
	t.mu.Lock()
	b := t.backend
	t.backend = nil
	t.mu.Unlock()
	if b == nil {
		return nil
	}
	if err := b.Close(); err != nil {
		return fmt.Errorf("close usage backend: %w", err)
	}
	return nil
}

// ExtractOpenAIUsage parses usage.{prompt_tokens,completion_tokens,total_tokens} from a JSON body.
func ExtractOpenAIUsage(body []byte) (prompt, completion, total int64) {
	var env struct {
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &env) != nil || env.Usage == nil {
		return 0, 0, 0
	}
	return env.Usage.PromptTokens, env.Usage.CompletionTokens, env.Usage.TotalTokens
}
