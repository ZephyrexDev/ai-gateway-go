// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build postgres

package pgusage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

func init() {
	usage.RegisterBifrostImporter(ImportBifrost)
}

// bifrostIDPrefix marks an imported row: its request_id is the prefix plus the
// Bifrost log id, which is how a re-run finds where the last one stopped.
const bifrostIDPrefix = "bifrost:"

// bifrostRow is the part of one Bifrost logstore row that carries usage.
type bifrostRow struct {
	ID             string
	Timestamp      time.Time
	ParentID       string
	ObjectType     string
	Provider       string
	Model          string
	VirtualKeyID   string
	VirtualKeyName string
	LatencyMs      *float64
	TokenUsage     string
	Cost           *float64
	Status         string
	ErrorDetails   string
	Stream         bool
}

// bifrostKind maps a Bifrost request type (object_type) to a gateway usage
// kind. Both spellings occur: "chat_completion_stream" in current releases,
// "chat.completion" in older ones. "" means the row is not usage (model lists,
// files, batches, response bookkeeping) and is skipped.
func bifrostKind(objectType string) string {
	t := strings.ReplaceAll(strings.ToLower(objectType), ".", "_")
	switch {
	case strings.HasPrefix(t, "responses_") && t != "responses_stream":
		return "" // retrieve, delete, cancel, input items: no model call
	case strings.Contains(t, "embedding"):
		return "embeddings"
	case strings.HasPrefix(t, "image_"):
		return "images"
	case strings.HasPrefix(t, "speech"), strings.HasPrefix(t, "transcription"):
		return "audio"
	case strings.HasPrefix(t, "chat_"), strings.HasPrefix(t, "text_"), t == "responses", t == "responses_stream":
		return "chat"
	}
	return ""
}

// bifrostStatus maps Bifrost's success/error status to an HTTP status: an
// error keeps the upstream's status_code when Bifrost recorded one.
func bifrostStatus(status, errorDetails string) int {
	if status == "success" {
		return 200
	}
	var e struct {
		StatusCode *int `json:"status_code"`
	}
	if json.Unmarshal([]byte(errorDetails), &e) == nil && e.StatusCode != nil && *e.StatusCode >= 400 {
		return *e.StatusCode
	}
	return 502
}

// bifrostTokens reads Bifrost's serialized LLM usage. A row with no usage (an
// error, an image call) or an unreadable one counts no tokens.
func bifrostTokens(raw string) (prompt, cached, completion, total int64) {
	var u struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		TotalTokens         int64 `json:"total_tokens"`
		PromptTokensDetails *struct {
			CachedReadTokens int64 `json:"cached_read_tokens"`
			CachedTokens     int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
	if raw == "" || json.Unmarshal([]byte(raw), &u) != nil {
		return 0, 0, 0, 0
	}
	if d := u.PromptTokensDetails; d != nil {
		cached = max(d.CachedReadTokens, d.CachedTokens)
	}
	total = u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	return u.PromptTokens, cached, u.CompletionTokens, total
}

// mapBifrost turns one Bifrost row into a usage record; ok is false for a row
// that is not usage. The model keeps the gateway's "<provider>/<model>" name,
// which is what Bifrost's callers sent and what the gateway serves.
func mapBifrost(r bifrostRow) (usage.Record, bool) {
	if r.Status == "processing" {
		return usage.Record{}, false
	}
	kind := bifrostKind(r.ObjectType)
	if kind == "" {
		return usage.Record{}, false
	}
	model := r.Model
	if r.Provider != "" && !strings.HasPrefix(model, r.Provider+"/") {
		model = r.Provider + "/" + model
	}
	keyID := r.VirtualKeyID
	if keyID == "" {
		keyID = "anonymous"
	}
	tags := map[string]string{"source": "bifrost"}
	if r.VirtualKeyName != "" {
		tags["bifrost_virtual_key"] = r.VirtualKeyName
	}
	if r.ParentID != "" {
		tags["bifrost_parent"] = r.ParentID // a fallback attempt of that request
	}
	if r.Stream {
		tags["stream"] = "true"
	}
	rec := usage.Record{
		Timestamp:      r.Timestamp.UTC(),
		RequestID:      bifrostIDPrefix + r.ID,
		KeyID:          keyID,
		Tags:           tags,
		Kind:           kind,
		ModelOrService: model,
		Status:         bifrostStatus(r.Status, r.ErrorDetails),
	}
	if r.LatencyMs != nil && *r.LatencyMs > 0 {
		rec.LatencyMs = int64(math.Round(*r.LatencyMs))
	}
	rec.PromptTokens, rec.CachedTokens, rec.CompletionTokens, rec.TotalTokens = bifrostTokens(r.TokenUsage)
	if r.Cost != nil && *r.Cost > 0 {
		rec.CostUSD = *r.Cost
	}
	return rec, true
}

// ImportBifrost copies Bifrost's request log into the usage store, oldest
// first, one transaction per batch (raw rows and rollup together, as the
// gateway writes them). Rows are read in (timestamp, id) order under the "C"
// collation, so a re-run resumes after the last row an earlier run committed
// and never counts a row twice. Run it once Bifrost no longer takes traffic:
// a row still "processing" is skipped, and a later run resumes past it.
func ImportBifrost(ctx context.Context, o usage.BifrostImportOptions) (usage.BifrostImportReport, error) {
	var rep usage.BifrostImportReport
	table := o.SourceTable
	if table == "" {
		table = "logs"
	}
	batch := positive(o.BatchSize, defaultBatch)
	srcCfg, err := pgxpool.ParseConfig(o.SourceDSN)
	if err != nil {
		return rep, errors.New("parse bifrost DSN: invalid connection string") // never echo the DSN
	}
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	src, err := pgxpool.NewWithConfig(cctx, srcCfg)
	if err != nil {
		return rep, fmt.Errorf("open bifrost database: %w", err)
	}
	defer src.Close()
	if err := src.Ping(cctx); err != nil {
		return rep, fmt.Errorf("reach bifrost database: %w", err)
	}

	dest := o.Dest
	dest.SpoolPath = "" // an import fails loudly instead of spooling
	dst, err := Open(ctx, dest)
	if err != nil {
		return rep, err
	}
	defer func() { _ = dst.Close() }()

	after, afterID, err := dst.lastBifrostRow(ctx)
	if err != nil {
		return rep, err
	}
	if afterID != "" {
		rep.ResumedAfter = afterID
	}
	q := `SELECT id, "timestamp", COALESCE(parent_request_id, ''), COALESCE(object_type, ''),
			COALESCE(provider, ''), COALESCE(model, ''), COALESCE(virtual_key_id, ''),
			COALESCE(virtual_key_name, ''), latency, COALESCE(token_usage, ''), cost, status,
			CASE WHEN status = 'error' THEN COALESCE(error_details, '') ELSE '' END, COALESCE(stream, false)
		FROM ` + pgx.Identifier{table}.Sanitize() + `
		WHERE ("timestamp", id COLLATE "C") > ($1::timestamptz, $2::text COLLATE "C")
		ORDER BY "timestamp", id COLLATE "C"
		LIMIT $3`
	for {
		rows, err := src.Query(ctx, q, after, afterID, batch)
		if err != nil {
			return rep, fmt.Errorf("read bifrost logs: %w", err)
		}
		var recs []usage.Record
		n := 0
		for rows.Next() {
			var r bifrostRow
			if err := rows.Scan(&r.ID, &r.Timestamp, &r.ParentID, &r.ObjectType, &r.Provider, &r.Model,
				&r.VirtualKeyID, &r.VirtualKeyName, &r.LatencyMs, &r.TokenUsage, &r.Cost, &r.Status,
				&r.ErrorDetails, &r.Stream); err != nil {
				rows.Close()
				return rep, fmt.Errorf("read bifrost log row: %w", err)
			}
			n++
			after, afterID = r.Timestamp, r.ID
			if rec, ok := mapBifrost(r); ok {
				recs = append(recs, rec)
			} else {
				rep.Skipped++
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, fmt.Errorf("read bifrost logs: %w", err)
		}
		rep.Read += int64(n)
		if n == 0 {
			return rep, nil
		}
		if len(recs) > 0 && !o.DryRun {
			if err := dst.write(ctx, recs); err != nil {
				return rep, err
			}
		}
		rep.Imported += int64(len(recs))
		if n < batch {
			return rep, nil
		}
	}
}

// lastBifrostRow returns the newest imported Bifrost row's timestamp and id,
// or the year 1 and "" when nothing has been imported yet.
func (s *Store) lastBifrostRow(ctx context.Context) (time.Time, string, error) {
	var ts time.Time
	var id string
	err := s.pool.QueryRow(ctx, `SELECT ts, request_id FROM `+s.raw+`
		WHERE request_id LIKE '`+bifrostIDPrefix+`%'
		ORDER BY ts DESC, request_id COLLATE "C" DESC LIMIT 1`).Scan(&ts, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), "", nil
	}
	if err != nil {
		return time.Time{}, "", fmt.Errorf("find the last imported bifrost row: %w", err)
	}
	return ts, strings.TrimPrefix(id, bifrostIDPrefix), nil
}
