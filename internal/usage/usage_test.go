// SPDX-License-Identifier: AGPL-3.0-or-later

package usage

import (
	"path/filepath"
	"strings"
	"testing"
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
