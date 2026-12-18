// SPDX-License-Identifier: AGPL-3.0-or-later

// Package billing calculates upstream cost and customer-billable charges
// (with per-customer markup and monthly USD budgets) across LLM tokens,
// image generations, and MCP tool calls, and exports invoice-ready summaries
// and CSV ledgers.
package billing

import (
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ModelPrice defines per-unit USD pricing for one model or MCP service.
type ModelPrice struct {
	InputPer1MUSD       float64 `json:"input_per_1m_usd,omitempty"`
	OutputPer1MUSD      float64 `json:"output_per_1m_usd,omitempty"`
	CachedInputPer1MUSD float64 `json:"cached_input_per_1m_usd,omitempty"`
	ImageUSD            float64 `json:"image_usd,omitempty"`
	AudioRequestUSD     float64 `json:"audio_request_usd,omitempty"`
	MCPCallUSD          float64 `json:"mcp_call_usd,omitempty"`
	// Retail overrides (optional); when zero, CustomerConfig.MarkupPct is applied to upstream cost.
	RetailInputPer1MUSD   float64 `json:"retail_input_per_1m_usd,omitempty"`
	RetailOutputPer1MUSD  float64 `json:"retail_output_per_1m_usd,omitempty"`
	RetailImageUSD        float64 `json:"retail_image_usd,omitempty"`
	RetailAudioRequestUSD float64 `json:"retail_audio_request_usd,omitempty"`
	RetailMCPCallUSD      float64 `json:"retail_mcp_call_usd,omitempty"`
}

// CustomerConfig defines one billable tenant/customer and its budget/markup policy.
type CustomerConfig struct {
	ID               string  `json:"id"`
	Name             string  `json:"name,omitempty"`
	MarkupPct        float64 `json:"markup_pct,omitempty"`         // e.g. 25.0 for +25% over upstream cost
	MonthlyBudgetUSD float64 `json:"monthly_budget_usd,omitempty"` // 0 = unlimited
	SoftBudgetPct    float64 `json:"soft_budget_pct,omitempty"`    // e.g. 80.0 emits budget warning header
	HardCap          bool    `json:"hard_cap,omitempty"`           // true rejects requests with 402 at MonthlyBudgetUSD
	BillingCycleDay  int     `json:"billing_cycle_day,omitempty"`  // 1..28 (default 1)
}

// Charge is the computed upstream cost and customer-billable price for one request.
type Charge struct {
	CostUSD     float64 `json:"cost_usd"`
	BillableUSD float64 `json:"billable_usd"`
}

// Calculator computes Charge values from configured model pricing and customer markups.
type Calculator struct {
	prices    map[string]ModelPrice
	customers map[string]CustomerConfig
}

// NewCalculator constructs a Calculator from pricing and customer maps.
func NewCalculator(prices map[string]ModelPrice, customers []CustomerConfig) *Calculator {
	pm := make(map[string]ModelPrice, len(prices))
	for k, v := range prices {
		pm[k] = v
	}
	cm := make(map[string]CustomerConfig, len(customers))
	for _, c := range customers {
		if c.ID == "" {
			continue
		}
		if c.BillingCycleDay < 1 || c.BillingCycleDay > 28 {
			c.BillingCycleDay = 1
		}
		if c.SoftBudgetPct <= 0 {
			c.SoftBudgetPct = 80
		}
		cm[c.ID] = c
	}
	return &Calculator{prices: pm, customers: cm}
}

// Customer returns the CustomerConfig for clientID if configured.
func (c *Calculator) Customer(clientID string) (CustomerConfig, bool) {
	if c == nil || clientID == "" {
		return CustomerConfig{}, false
	}
	cfg, ok := c.customers[clientID]
	return cfg, ok
}

// Customers returns all configured customers sorted by ID.
func (c *Calculator) Customers() []CustomerConfig {
	if c == nil {
		return nil
	}
	out := make([]CustomerConfig, 0, len(c.customers))
	for _, v := range c.customers {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (c *Calculator) lookupPrice(modelOrService string) (ModelPrice, bool) {
	if c == nil {
		return ModelPrice{}, false
	}
	if p, ok := c.prices[modelOrService]; ok {
		return p, true
	}
	// Prefix wildcard fallback (e.g. "qwen-*" or "*").
	var bestPat string
	var bestPrice ModelPrice
	for pat, p := range c.prices {
		if pat == "*" && bestPat == "" {
			bestPat, bestPrice = pat, p
			continue
		}
		if prefix, ok := strings.CutSuffix(pat, "*"); ok && strings.HasPrefix(modelOrService, prefix) {
			if len(pat) > len(bestPat) {
				bestPat, bestPrice = pat, p
			}
		}
	}
	return bestPrice, bestPat != ""
}

func roundUSD(v float64) float64 {
	return math.Round(v*1e8) / 1e8
}

// Compute calculates CostUSD and BillableUSD for a completed request.
func (c *Calculator) Compute(clientID, kind, modelOrService string, promptTok, completionTok, cachedTok, images int64) Charge {
	p, ok := c.lookupPrice(modelOrService)
	if !ok {
		return Charge{}
	}
	nonCached := promptTok - cachedTok
	if nonCached < 0 {
		nonCached = 0
	}
	cost := (float64(nonCached)*p.InputPer1MUSD+float64(cachedTok)*p.CachedInputPer1MUSD+float64(completionTok)*p.OutputPer1MUSD)/1_000_000.0 +
		float64(images)*p.ImageUSD
	if kind == "mcp" {
		cost += p.MCPCallUSD
	}
	if strings.HasPrefix(kind, "audio") {
		cost += p.AudioRequestUSD
	}

	markup := 1.0
	if cust, hasCust := c.Customer(clientID); hasCust && cust.MarkupPct != 0 {
		markup = 1.0 + cust.MarkupPct/100.0
	}

	var billable float64
	if p.RetailInputPer1MUSD > 0 || p.RetailOutputPer1MUSD > 0 || p.RetailImageUSD > 0 || p.RetailAudioRequestUSD > 0 || p.RetailMCPCallUSD > 0 {
		inRate := p.RetailInputPer1MUSD
		if inRate == 0 {
			inRate = p.InputPer1MUSD * markup
		}
		outRate := p.RetailOutputPer1MUSD
		if outRate == 0 {
			outRate = p.OutputPer1MUSD * markup
		}
		imgRate := p.RetailImageUSD
		if imgRate == 0 {
			imgRate = p.ImageUSD * markup
		}
		audioRate := p.RetailAudioRequestUSD
		if audioRate == 0 {
			audioRate = p.AudioRequestUSD * markup
		}
		mcpRate := p.RetailMCPCallUSD
		if mcpRate == 0 {
			mcpRate = p.MCPCallUSD * markup
		}
		billable = (float64(promptTok)*inRate+float64(completionTok)*outRate)/1_000_000.0 +
			float64(images)*imgRate
		if kind == "mcp" {
			billable += mcpRate
		}
		if strings.HasPrefix(kind, "audio") {
			billable += audioRate
		}
	} else {
		billable = cost * markup
	}

	return Charge{
		CostUSD:     roundUSD(cost),
		BillableUSD: roundUSD(billable),
	}
}

// LineItem is one aggregated billing row (grouped by client + key + model/service).
type LineItem struct {
	Client           string  `json:"client"`
	KeyID            string  `json:"key_id"`
	Team             string  `json:"team,omitempty"`
	Kind             string  `json:"kind"`
	ModelOrService   string  `json:"model_or_service"`
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	TotalTokens      int64   `json:"total_tokens"`
	Images           int64   `json:"images"`
	MCPCalls         int64   `json:"mcp_calls"`
	CostUSD          float64 `json:"cost_usd"`
	BillableUSD      float64 `json:"billable_usd"`
	MarginUSD        float64 `json:"margin_usd"`
}

// Report is an invoice-ready billing summary returned by GET /admin/billing/summary.
type Report struct {
	From             string     `json:"from,omitempty"`
	To               string     `json:"to,omitempty"`
	ClientFilter     string     `json:"client,omitempty"`
	TotalRequests    int64      `json:"total_requests"`
	TotalTokens      int64      `json:"total_tokens"`
	TotalImages      int64      `json:"total_images"`
	TotalMCPCalls    int64      `json:"total_mcp_calls"`
	TotalCostUSD     float64    `json:"total_cost_usd"`
	TotalBillableUSD float64    `json:"total_billable_usd"`
	TotalMarginUSD   float64    `json:"total_margin_usd"`
	Items            []LineItem `json:"items"`
}

// WriteCSV serializes Report.Items as an accounting-ready CSV table.
func WriteCSV(w io.Writer, report Report) error {
	cw := csv.NewWriter(w)
	header := []string{
		"client", "key_id", "team", "kind", "model_or_service",
		"requests", "errors", "prompt_tokens", "completion_tokens",
		"total_tokens", "images", "mcp_calls",
		"cost_usd", "billable_usd", "margin_usd",
	}
	if err := cw.Write(header); err != nil {
		return fmt.Errorf("write csv header: %w", err)
	}
	for _, it := range report.Items {
		row := []string{
			it.Client,
			it.KeyID,
			it.Team,
			it.Kind,
			it.ModelOrService,
			strconv.FormatInt(it.Requests, 10),
			strconv.FormatInt(it.Errors, 10),
			strconv.FormatInt(it.PromptTokens, 10),
			strconv.FormatInt(it.CompletionTokens, 10),
			strconv.FormatInt(it.TotalTokens, 10),
			strconv.FormatInt(it.Images, 10),
			strconv.FormatInt(it.MCPCalls, 10),
			fmt.Sprintf("%.6f", it.CostUSD),
			fmt.Sprintf("%.6f", it.BillableUSD),
			fmt.Sprintf("%.6f", it.MarginUSD),
		}
		if err := cw.Write(row); err != nil {
			return fmt.Errorf("write csv row: %w", err)
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return fmt.Errorf("flush csv: %w", err)
	}
	return nil
}

// CycleStart returns the UTC start of the current billing cycle for day (1..28).
func CycleStart(now time.Time, cycleDay int) time.Time {
	u := now.UTC()
	if cycleDay < 1 || cycleDay > 28 {
		cycleDay = 1
	}
	year, month, day := u.Date()
	if day < cycleDay {
		month--
		if month < time.January {
			month = time.December
			year--
		}
	}
	return time.Date(year, month, cycleDay, 0, 0, 0, 0, time.UTC)
}
