// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build postgres

package pgusage

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

func f64(v float64) *float64 { return &v }

func TestBifrostKind(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"chat_completion":        "chat",
		"chat_completion_stream": "chat",
		"chat.completion":        "chat",
		"text_completion":        "chat",
		"text.completion":        "chat",
		"responses":              "chat",
		"responses_stream":       "chat",
		"responses_retrieve":     "",
		"responses_delete":       "",
		"embedding":              "embeddings",
		"image_generation":       "images",
		"image_edit_stream":      "images",
		"speech":                 "audio",
		"transcription_stream":   "audio",
		"list_models":            "",
		"batch_create":           "",
		"file_upload":            "",
		"":                       "",
	} {
		if got := bifrostKind(in); got != want {
			t.Errorf("bifrostKind(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBifrostStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status, details string
		want            int
	}{
		{"success", "", 200},
		{"error", `{"status_code":429,"error":{"message":"slow down"}}`, 429},
		{"error", `{"status_code":200}`, 502},
		{"error", `{"error":{"message":"refused"}}`, 502},
		{"error", "not json", 502},
	}
	for _, c := range cases {
		if got := bifrostStatus(c.status, c.details); got != c.want {
			t.Errorf("bifrostStatus(%q, %q) = %d, want %d", c.status, c.details, got, c.want)
		}
	}
}

func TestBifrostTokens(t *testing.T) {
	t.Parallel()
	p, c, o, tot := bifrostTokens(`{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_read_tokens":4}}`)
	if p != 10 || c != 4 || o != 5 || tot != 15 {
		t.Fatalf("tokens = %d %d %d %d", p, c, o, tot)
	}
	if p, c, o, tot = bifrostTokens(`{"prompt_tokens":3,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":1}}`); p != 3 || c != 1 || o != 2 || tot != 5 {
		t.Fatalf("total from parts = %d %d %d %d", p, c, o, tot)
	}
	for _, raw := range []string{"", "null", "{oops"} {
		if p, c, o, tot = bifrostTokens(raw); p+c+o+tot != 0 {
			t.Fatalf("bifrostTokens(%q) = %d %d %d %d", raw, p, c, o, tot)
		}
	}
}

func TestMapBifrost(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 12, 20, 10, 0, 0, 0, time.FixedZone("est", -5*3600))
	rec, ok := mapBifrost(bifrostRow{
		ID: "abc", Timestamp: ts, ParentID: "root", ObjectType: "chat_completion_stream",
		Provider: "24gb", Model: "aura-4b", VirtualKeyID: "vk-1", VirtualKeyName: "owui",
		LatencyMs: f64(1234.6), TokenUsage: `{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}`,
		Cost: f64(0.002), Status: "success", Stream: true,
	})
	if !ok {
		t.Fatal("a completed chat row must map")
	}
	want := usage.Record{
		Timestamp: ts.UTC(), RequestID: "bifrost:abc", KeyID: "vk-1", Kind: "chat", ModelOrService: "24gb/aura-4b",
		Status: 200, LatencyMs: 1235, PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10, CostUSD: 0.002,
	}
	got := rec
	got.Tags = nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("record = %+v\nwant     %+v", got, want)
	}
	if rec.Tags["source"] != "bifrost" || rec.Tags["bifrost_virtual_key"] != "owui" || rec.Tags["bifrost_parent"] != "root" || rec.Tags["stream"] != "true" {
		t.Fatalf("tags = %v", rec.Tags)
	}

	anon, ok := mapBifrost(bifrostRow{ID: "e", Timestamp: ts, ObjectType: "embedding", Provider: "3-5gb", Model: "3-5gb/nomic", Status: "error", ErrorDetails: `{"status_code":503}`})
	if !ok || anon.KeyID != "anonymous" || anon.ModelOrService != "3-5gb/nomic" || anon.Status != 503 || anon.Kind != "embeddings" || len(anon.Tags) != 1 {
		t.Fatalf("anonymous error row = %+v", anon)
	}
	for _, r := range []bifrostRow{
		{ID: "p", ObjectType: "chat_completion", Status: "processing"},
		{ID: "l", ObjectType: "list_models", Status: "success"},
	} {
		if _, ok := mapBifrost(r); ok {
			t.Fatalf("row %+v must be skipped", r)
		}
	}
}

func TestImportBifrostRefusesABadDSN(t *testing.T) {
	t.Parallel()
	_, err := ImportBifrost(context.Background(), usage.BifrostImportOptions{SourceDSN: "postgres://u:secret@[::1"})
	if err == nil || err.Error() != "parse bifrost DSN: invalid connection string" {
		t.Fatalf("err = %v", err)
	}
}

// TestImportBifrostIntegration copies a Bifrost-shaped log table into a fresh
// usage store, re-runs to prove it resumes without double counting, and checks
// a dry run writes nothing.
func TestImportBifrostIntegration(t *testing.T) {
	dsn := os.Getenv("AI_GATEWAY_PG_TEST_DSN")
	if dsn == "" {
		t.Skip("AI_GATEWAY_PG_TEST_DSN not set")
	}
	ctx := context.Background()
	n := time.Now().UnixNano()
	src, dst := fmt.Sprintf("bifrost_logs_it_%d", n), fmt.Sprintf("usage_bf_it_%d", n)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(`DROP TABLE IF EXISTS %s, %s, %s_daily`, src, dst, dst))
	})
	// The columns the importer reads, as Bifrost's logstore declares them.
	if _, err := pool.Exec(ctx, `CREATE TABLE `+src+` (
		id varchar(255) PRIMARY KEY, parent_request_id varchar(255), "timestamp" timestamptz NOT NULL,
		object_type varchar(255) NOT NULL, provider varchar(255) NOT NULL, model varchar(255) NOT NULL,
		virtual_key_id varchar(255), virtual_key_name varchar(255), latency double precision,
		token_usage text, cost double precision, status varchar(50) NOT NULL, error_details text,
		stream boolean DEFAULT false)`); err != nil {
		t.Fatalf("create source: %v", err)
	}
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	insert := func(id string, at time.Time, object, status, usageJSON string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO `+src+` (id, "timestamp", object_type, provider, model, latency, token_usage, status, error_details)
			VALUES ($1, $2, $3, '24gb', 'aura-4b', 100, $4, $5, $6)`, id, at, object, usageJSON, status, `{"status_code":500}`); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	// Two rows share a timestamp, so the resume key needs the id as well.
	insert("b", base, "chat_completion", "success", `{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}`)
	insert("a", base, "chat_completion", "success", `{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}`)
	insert("c", base.Add(time.Minute), "list_models", "success", "")
	insert("d", base.Add(2*time.Minute), "chat_completion", "error", "")
	insert("e", base.Add(3*time.Minute), "chat_completion", "processing", "")

	opts := usage.BifrostImportOptions{SourceDSN: dsn, SourceTable: src, Dest: usage.PostgresOptions{DSN: dsn, Table: dst}, BatchSize: 2}
	dry := opts
	dry.DryRun = true
	rep, err := ImportBifrost(ctx, dry)
	if err != nil || rep.Read != 5 || rep.Imported != 3 || rep.Skipped != 2 {
		t.Fatalf("dry run = %+v, %v", rep, err)
	}
	count := func() (rows, requests, errs, tokens int64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+dst).Scan(&rows); err != nil {
			t.Fatalf("count raw: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(requests),0), COALESCE(sum(errors),0), COALESCE(sum(total_tokens),0) FROM `+dst+`_daily`).Scan(&requests, &errs, &tokens); err != nil {
			t.Fatalf("count rollup: %v", err)
		}
		return
	}
	if rows, _, _, _ := count(); rows != 0 {
		t.Fatalf("dry run wrote %d rows", rows)
	}

	rep, err = ImportBifrost(ctx, opts)
	if err != nil || rep.Imported != 3 || rep.ResumedAfter != "" {
		t.Fatalf("first import = %+v, %v", rep, err)
	}
	if rows, req, errs, tok := count(); rows != 3 || req != 3 || errs != 1 || tok != 9 {
		t.Fatalf("after import: rows %d requests %d errors %d tokens %d", rows, req, errs, tok)
	}

	// A re-run resumes after "d" and writes nothing again; a new row is picked up.
	insert("f", base.Add(4*time.Minute), "embedding", "success", `{"prompt_tokens":5,"total_tokens":5}`)
	rep, err = ImportBifrost(ctx, opts)
	if err != nil || rep.Imported != 1 || rep.ResumedAfter != "d" {
		t.Fatalf("re-run = %+v, %v", rep, err)
	}
	if rows, req, _, tok := count(); rows != 4 || req != 4 || tok != 14 {
		t.Fatalf("after re-run: rows %d requests %d tokens %d", rows, req, tok)
	}
}
