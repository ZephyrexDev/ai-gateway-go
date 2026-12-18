// SPDX-License-Identifier: AGPL-3.0-or-later

// Package usage tracks per-key, per-client, and per-model token, image, and MCP
// usage with durable append-only JSONL persistence and Prometheus /metrics output.
package usage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Record represents one completed gateway call.
type Record struct {
	Timestamp        time.Time `json:"ts"`
	RequestID        string    `json:"request_id,omitempty"`
	KeyID            string    `json:"key_id"`
	Client           string    `json:"client,omitempty"`
	Kind             string    `json:"kind"` // chat, embeddings, images, systemone, mcp
	ModelOrService   string    `json:"model_or_service"`
	ToolName         string    `json:"tool_name,omitempty"`
	Target           string    `json:"target,omitempty"`
	UpstreamURL      string    `json:"upstream_url,omitempty"`
	Status           int       `json:"status"`
	LatencyMs        int64     `json:"latency_ms"`
	PromptTokens     int64     `json:"prompt_tokens,omitempty"`
	CompletionTokens int64     `json:"completion_tokens,omitempty"`
	TotalTokens      int64     `json:"total_tokens,omitempty"`
	ImageCount       int64     `json:"image_count,omitempty"`
}

// Bucket aggregates counters for one dimension (key, client, or model).
type Bucket struct {
	Requests         int64 `json:"requests"`
	Errors           int64 `json:"errors"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	Images           int64 `json:"images"`
	MCPCalls         int64 `json:"mcp_calls"`
	TotalLatencyMs   int64 `json:"total_latency_ms"`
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
}

// Snapshot is returned by GET /admin/usage.
type Snapshot struct {
	Total    Bucket            `json:"total"`
	ByKey    map[string]Bucket `json:"by_key"`
	ByClient map[string]Bucket `json:"by_client"`
	ByModel  map[string]Bucket `json:"by_model"`
}

// Tracker records usage in memory and optionally appends to a durable JSONL ledger.
type Tracker struct {
	mu      sync.Mutex
	logPath string
	file    *os.File
	total   Bucket
	byKey   map[string]Bucket
	byCli   map[string]Bucket
	byModel map[string]Bucket
	onToken func(keyID string, totalTokens int64)
}

// NewTracker creates a Tracker, replaying any existing JSONL ledger at logPath.
func NewTracker(logPath string, onToken func(keyID string, totalTokens int64)) (*Tracker, error) {
	t := &Tracker{
		logPath: logPath,
		byKey:   make(map[string]Bucket),
		byCli:   make(map[string]Bucket),
		byModel: make(map[string]Bucket),
		onToken: onToken,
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

// Record stores r in memory, appends to the JSONL ledger, and notifies budget hooks.
func (t *Tracker) Record(r Record) {
	if r.Timestamp.IsZero() {
		r.Timestamp = time.Now().UTC()
	}
	if r.KeyID == "" {
		r.KeyID = "anonymous"
	}
	if r.TotalTokens == 0 && (r.PromptTokens > 0 || r.CompletionTokens > 0) {
		r.TotalTokens = r.PromptTokens + r.CompletionTokens
	}

	t.mu.Lock()
	t.ingestLocked(r)
	if t.file != nil {
		if line, err := json.Marshal(r); err == nil {
			_, _ = t.file.Write(append(line, '\n'))
		}
	}
	cb := t.onToken
	t.mu.Unlock()

	if cb != nil && r.TotalTokens > 0 {
		cb(r.KeyID, r.TotalTokens)
	}
}

// KeyTokenTotals returns cumulative total_tokens per key (used to seed budgets on startup).
func (t *Tracker) KeyTokenTotals() map[string]int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]int64, len(t.byKey))
	for k, b := range t.byKey {
		out[k] = b.TotalTokens
	}
	return out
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
