// SPDX-License-Identifier: AGPL-3.0-or-later

// Package usage tracks per-key, per-client, and per-model token, image, MCP,
// cost, and billable USD usage with durable append-only JSONL persistence,
// invoice-ready billing reports, and Prometheus /metrics output.
package usage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/JamesonRGrieve/ai-gateway-go/internal/billing"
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

// Tracker records usage in memory and optionally appends to a durable JSONL ledger.
type Tracker struct {
	mu      sync.Mutex
	logPath string
	file    *os.File
	calc    *billing.Calculator
	records []Record
	total   Bucket
	byKey   map[string]Bucket
	byCli   map[string]Bucket
	byModel map[string]Bucket
	onUsage Hook
}

// NewTracker creates a Tracker, replaying any existing JSONL ledger at logPath.
func NewTracker(logPath string, calc *billing.Calculator, onUsage Hook) (*Tracker, error) {
	t := &Tracker{
		logPath: logPath,
		calc:    calc,
		byKey:   make(map[string]Bucket),
		byCli:   make(map[string]Bucket),
		byModel: make(map[string]Bucket),
		onUsage: onUsage,
	}
	if logPath != "" {
		if err := t.replay(logPath); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
			return nil, fmt.Errorf("create usage log dir: %w", err)
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
		if err != nil {
			return nil, fmt.Errorf("open usage log %s: %w", logPath, err)
		}
		t.file = f
	}
	return t, nil
}

func (t *Tracker) replay(path string) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open usage ledger %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec Record
		if json.Unmarshal([]byte(line), &rec) == nil {
			t.ingestLocked(rec)
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan usage ledger %s: %w", path, err)
	}
	return nil
}

func (t *Tracker) ingestLocked(r Record) {
	if r.KeyID == "" {
		r.KeyID = "anonymous"
	}
	if r.TotalTokens == 0 && (r.PromptTokens > 0 || r.CompletionTokens > 0) {
		r.TotalTokens = r.PromptTokens + r.CompletionTokens
	}
	t.records = append(t.records, r)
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

// Record prices r (if CostUSD/BillableUSD are unset), stores it, appends to JSONL,
// and notifies budget hooks. Returns the computed billing.Charge.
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
	if t.file != nil {
		if line, err := json.Marshal(r); err == nil {
			_, _ = t.file.Write(append(line, '\n'))
		}
	}
	cb := t.onUsage
	t.mu.Unlock()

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
func (t *Tracker) CustomerCycleSpendTotals(now time.Time) map[string]float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]float64)
	for _, r := range t.records {
		if r.Client == "" || r.BillableUSD <= 0 {
			continue
		}
		cycleDay := 1
		if t.calc != nil {
			if c, ok := t.calc.Customer(r.Client); ok {
				cycleDay = c.BillingCycleDay
			}
		}
		start := billing.CycleStart(now, cycleDay)
		if !r.Timestamp.Before(start) {
			out[r.Client] = roundUSD(out[r.Client] + r.BillableUSD)
		}
	}
	return out
}

// BillingReport aggregates an invoice-ready billing.Report filtered by optional
// client and [from, to] UTC time window.
func (t *Tracker) BillingReport(clientFilter string, from, to time.Time) billing.Report {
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
	sort.Slice(items, func(i, j int) bool {
		if items[i].Client != items[j].Client {
			return items[i].Client < items[j].Client
		}
		if items[i].KeyID != items[j].KeyID {
			return items[i].KeyID < items[j].KeyID
		}
		return items[i].ModelOrService < items[j].ModelOrService
	})
	rep.Items = items
	return rep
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
	return b.String()
}

// Close flushes and closes the underlying JSONL ledger file if open.
func (t *Tracker) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.file != nil {
		err := t.file.Close()
		t.file = nil
		if err != nil {
			return fmt.Errorf("close usage ledger: %w", err)
		}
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
