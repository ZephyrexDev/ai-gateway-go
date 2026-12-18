// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestCalculatorPricingMarkupRetailAndCSV(t *testing.T) {
	calc := NewCalculator(
		map[string]ModelPrice{
			"qwen-*": {
				InputPer1MUSD:       1.0,
				CachedInputPer1MUSD: 0.2,
				OutputPer1MUSD:      2.0,
			},
			"sdxl": {
				ImageUSD:       0.04,
				RetailImageUSD: 0.06,
			},
			"nextcloud": {
				MCPCallUSD: 0.001,
			},
		},
		[]CustomerConfig{
			{ID: "globex", Name: "Globex Corp", MarkupPct: 25, MonthlyBudgetUSD: 50, HardCap: true, BillingCycleDay: 15},
			{ID: "zephyrex", Name: "Zephyrex", MarkupPct: 0},
		},
	)

	// Prefix match + 25% customer markup + cached token discount.
	ch := calc.Compute("globex", "chat", "qwen-72gb", 1_000_000, 500_000, 500_000, 0)
	// Cost = (500k*1 + 500k*0.2 + 500k*2)/1M = 0.5 + 0.1 + 1.0 = 1.60; Billable = 1.60 * 1.25 = 2.00
	if ch.CostUSD != 1.6 || ch.BillableUSD != 2.0 {
		t.Fatalf("unexpected qwen charge: %+v", ch)
	}

	// Retail override takes precedence over markup_pct.
	imgCh := calc.Compute("globex", "images", "sdxl", 0, 0, 0, 2)
	if imgCh.CostUSD != 0.08 || imgCh.BillableUSD != 0.12 {
		t.Fatalf("unexpected image charge: %+v", imgCh)
	}

	// MCP per-call pricing.
	mcpCh := calc.Compute("globex", "mcp", "nextcloud", 0, 0, 0, 0)
	if mcpCh.CostUSD != 0.001 || mcpCh.BillableUSD != 0.00125 {
		t.Fatalf("unexpected mcp charge: %+v", mcpCh)
	}

	// Audio per-request pricing (with markup and retail override).
	audioCalc := NewCalculator(map[string]ModelPrice{
		"speaches/*": {AudioRequestUSD: 0.01},
		"tts-pro":    {AudioRequestUSD: 0.01, RetailAudioRequestUSD: 0.03},
	}, []CustomerConfig{{ID: "globex", MarkupPct: 25}})
	aCh := audioCalc.Compute("globex", "audio_transcription", "speaches/whisper-1", 0, 0, 0, 0)
	if aCh.CostUSD != 0.01 || aCh.BillableUSD != 0.0125 {
		t.Fatalf("unexpected audio markup charge: %+v", aCh)
	}
	rCh := audioCalc.Compute("globex", "audio_speech", "tts-pro", 0, 0, 0, 0)
	if rCh.CostUSD != 0.01 || rCh.BillableUSD != 0.03 {
		t.Fatalf("unexpected audio retail charge: %+v", rCh)
	}

	// Billing cycle start before and after cycle day 15.
	before := CycleStart(time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC), 15)
	if before != time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("unexpected before cycle start: %v", before)
	}
	after := CycleStart(time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC), 15)
	if after != time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("unexpected after cycle start: %v", after)
	}

	// CSV export.
	var buf bytes.Buffer
	err := WriteCSV(&buf, Report{
		Items: []LineItem{{
			Client: "globex", KeyID: "globex-app", Kind: "chat", ModelOrService: "qwen-72gb",
			Requests: 1, PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500,
			CostUSD: 0.002, BillableUSD: 0.0025, MarginUSD: 0.0005,
		}},
	})
	if err != nil {
		t.Fatalf("WriteCSV: %v", err)
	}
	csvOut := buf.String()
	if !strings.Contains(csvOut, "client,key_id,team") || !strings.Contains(csvOut, "globex,globex-app,,chat,qwen-72gb") {
		t.Fatalf("unexpected CSV:\n%s", csvOut)
	}
}
