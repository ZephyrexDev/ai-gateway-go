// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build postgres

// Package pgusage is the optional Postgres usage backend, for gateways whose
// volume outgrows the in-memory JSONL ledger. Records queue in memory and a
// single writer COPYs them in batches, upserting a daily rollup in the same
// transaction; the tracker seeds its totals and budgets from the rollup and
// runs billing reports as SQL, so memory never holds the record history.
//
// While Postgres refuses writes, batches spill to an optional JSONL spool and
// are re-imported once it answers again. It is linked only into binaries built
// with -tags postgres.
package pgusage

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ZephyrexDev/ai-gateway-go/internal/billing"
	"github.com/ZephyrexDev/ai-gateway-go/internal/usage"
)

func init() {
	usage.RegisterPostgres(func(ctx context.Context, o usage.PostgresOptions) (usage.Backend, error) {
		s, err := Open(ctx, o)
		if err != nil {
			return nil, err // not a typed-nil *Store inside the interface
		}
		return s, nil
	})
}

const (
	defaultTable     = "usage_records"
	defaultBatch     = 1000
	defaultQueue     = 65536
	defaultFlush     = 250 * time.Millisecond
	defaultMaxConns  = 4
	connectTimeout   = 10 * time.Second
	writeTimeout     = 10 * time.Second
	enqueueWait      = time.Second
	outageBackoff    = 5 * time.Second
	spoolLineMaxSize = 4 * 1024 * 1024
)

var (
	errClosed    = errors.New("postgres usage backend is closed")
	errQueueFull = errors.New("postgres usage queue is full; record dropped")
)

// copyColumns is the raw table's write order; row() must match it.
var copyColumns = []string{
	"ts", "request_id", "key_id", "client", "team", "tags", "kind", "model_or_service",
	"tool_name", "target", "upstream_url", "status", "latency_ms", "prompt_tokens",
	"cached_tokens", "completion_tokens", "total_tokens", "image_count", "cost_usd", "billable_usd",
}

// Store is the Postgres usage backend.
type Store struct {
	pool     *pgxpool.Pool
	raw      string // quoted raw table
	daily    string // quoted rollup table
	rawName  string
	batch    int
	interval time.Duration
	spool    string

	q      chan usage.Record
	mu     sync.RWMutex // guards closed against Append racing Close
	closed bool
	wg     sync.WaitGroup

	// writer-goroutine state
	downUntil    time.Time
	spoolPending bool

	written, spooled, dropped, writeErrors atomic.Int64
}

// Open connects, creates the tables if needed, re-imports any spool, and
// starts the writer.
func Open(ctx context.Context, o usage.PostgresOptions) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(o.DSN)
	if err != nil {
		// The parse error can echo the DSN, which may hold a password.
		return nil, errors.New("parse usage postgres DSN: invalid connection string")
	}
	maxConns := o.MaxConns
	if maxConns <= 0 {
		maxConns = defaultMaxConns
	}
	cfg.MaxConns = int32(min(maxConns, 1024))
	table := o.Table
	if table == "" {
		table = defaultTable
	}
	s := &Store{
		raw:      pgx.Identifier{table}.Sanitize(),
		daily:    pgx.Identifier{table + "_daily"}.Sanitize(),
		rawName:  table,
		batch:    positive(o.BatchSize, defaultBatch),
		interval: o.FlushInterval,
		spool:    o.SpoolPath,
		q:        make(chan usage.Record, positive(o.QueueSize, defaultQueue)),
	}
	if s.interval <= 0 {
		s.interval = defaultFlush
	}
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(cctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open usage postgres pool: %w", err)
	}
	s.pool = pool
	if err := pool.Ping(cctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("reach usage postgres: %w", err)
	}
	if err := s.migrate(cctx); err != nil {
		pool.Close()
		return nil, err
	}
	if s.spool != "" {
		s.spoolPending = true
		s.importSpool(ctx)
	}
	// The writer outlives Open's (start-up) deadline but keeps its values.
	s.wg.Add(1)
	go s.run(context.WithoutCancel(ctx))
	return s, nil
}

func positive(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// schema returns the idempotent DDL, one statement per element.
func (s *Store) schema() []string {
	idx := func(suffix string) string { return pgx.Identifier{s.rawName + suffix}.Sanitize() }
	return []string{
		`CREATE TABLE IF NOT EXISTS ` + s.raw + ` (
			id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			ts                timestamptz      NOT NULL,
			request_id        text             NOT NULL DEFAULT '',
			key_id            text             NOT NULL,
			client            text             NOT NULL DEFAULT '',
			team              text             NOT NULL DEFAULT '',
			tags              jsonb,
			kind              text             NOT NULL,
			model_or_service  text             NOT NULL DEFAULT '',
			tool_name         text             NOT NULL DEFAULT '',
			target            text             NOT NULL DEFAULT '',
			upstream_url      text             NOT NULL DEFAULT '',
			status            integer          NOT NULL,
			latency_ms        bigint           NOT NULL DEFAULT 0,
			prompt_tokens     bigint           NOT NULL DEFAULT 0,
			cached_tokens     bigint           NOT NULL DEFAULT 0,
			completion_tokens bigint           NOT NULL DEFAULT 0,
			total_tokens      bigint           NOT NULL DEFAULT 0,
			image_count       bigint           NOT NULL DEFAULT 0,
			cost_usd          double precision NOT NULL DEFAULT 0,
			billable_usd      double precision NOT NULL DEFAULT 0
		)`,
		// Append-only by time: a BRIN index stays tiny at any volume.
		`CREATE INDEX IF NOT EXISTS ` + idx("_ts_brin") + ` ON ` + s.raw + ` USING brin (ts)`,
		`CREATE INDEX IF NOT EXISTS ` + idx("_client_ts_idx") + ` ON ` + s.raw + ` (client, ts)`,
		`CREATE TABLE IF NOT EXISTS ` + s.daily + ` (
			day               date             NOT NULL,
			key_id            text             NOT NULL,
			client            text             NOT NULL,
			team              text             NOT NULL,
			kind              text             NOT NULL,
			model_or_service  text             NOT NULL,
			requests          bigint           NOT NULL,
			errors            bigint           NOT NULL,
			prompt_tokens     bigint           NOT NULL,
			completion_tokens bigint           NOT NULL,
			total_tokens      bigint           NOT NULL,
			images            bigint           NOT NULL,
			latency_ms        bigint           NOT NULL,
			cost_usd          double precision NOT NULL,
			billable_usd      double precision NOT NULL,
			PRIMARY KEY (day, key_id, client, team, kind, model_or_service)
		)`,
	}
}

func (s *Store) migrate(ctx context.Context) error {
	for _, stmt := range s.schema() {
		if _, err := s.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("create usage tables: %w", err)
		}
	}
	return nil
}

// Append queues r for the writer. It waits up to a second for room, then
// drops the record and counts it, so a stalled database never stalls requests.
func (s *Store) Append(r usage.Record) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return errClosed
	}
	select {
	case s.q <- r:
		return nil
	default:
	}
	t := time.NewTimer(enqueueWait)
	defer t.Stop()
	select {
	case s.q <- r:
		return nil
	case <-t.C:
		s.dropped.Add(1)
		return errQueueFull
	}
}

// Close stops accepting records, writes what is queued, and closes the pool.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.q)
	s.mu.Unlock()
	s.wg.Wait()
	s.pool.Close()
	return nil
}

func (s *Store) run(ctx context.Context) {
	defer s.wg.Done()
	tick := time.NewTicker(s.interval)
	defer tick.Stop()
	batch := make([]usage.Record, 0, s.batch)
	for {
		select {
		case r, ok := <-s.q:
			if !ok {
				s.flush(ctx, batch)
				return
			}
			batch = append(batch, r)
			if len(batch) >= s.batch {
				s.flush(ctx, batch)
				batch = batch[:0]
			}
		case <-tick.C:
			if len(batch) > 0 {
				s.flush(ctx, batch)
				batch = batch[:0]
			}
			if s.spoolPending && time.Now().After(s.downUntil) {
				s.importSpool(ctx)
			}
		}
	}
}

// flush writes one batch, or spills it while the database is refusing writes.
func (s *Store) flush(ctx context.Context, batch []usage.Record) {
	if len(batch) == 0 {
		return
	}
	if time.Now().Before(s.downUntil) {
		s.spill(batch)
		return
	}
	wctx, cancel := context.WithTimeout(ctx, writeTimeout)
	err := s.write(wctx, batch)
	cancel()
	if err != nil {
		s.writeErrors.Add(1)
		s.downUntil = time.Now().Add(outageBackoff)
		s.spill(batch)
		return
	}
	s.written.Add(int64(len(batch)))
}

// write COPYs batch into the raw table and folds it into the daily rollup in
// one transaction.
func (s *Store) write(ctx context.Context, batch []usage.Record) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin usage write: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	rows := make([][]any, len(batch))
	for i := range batch {
		rows[i] = row(batch[i])
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{s.rawName}, copyColumns, pgx.CopyFromRows(rows)); err != nil {
		return fmt.Errorf("copy usage records: %w", err)
	}
	if _, err := tx.Exec(ctx, s.upsertSQL(), rollupArgs(rollup(batch))...); err != nil {
		return fmt.Errorf("upsert usage rollup: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit usage write: %w", err)
	}
	return nil
}

func row(r usage.Record) []any {
	var tags any
	if len(r.Tags) > 0 {
		tags = r.Tags
	}
	return []any{
		r.Timestamp.UTC(), r.RequestID, r.KeyID, r.Client, r.Team, tags, r.Kind, r.ModelOrService,
		r.ToolName, r.Target, r.UpstreamURL, int32(r.Status), r.LatencyMs, r.PromptTokens,
		r.CachedTokens, r.CompletionTokens, r.TotalTokens, r.ImageCount, r.CostUSD, r.BillableUSD,
	}
}

// groupKey is one daily rollup row's identity.
type groupKey struct {
	day                                   time.Time
	keyID, client, team, kind, modelOrSvc string
}

// group is one daily rollup row's counters.
type group struct {
	groupKey
	requests, errors, prompt, completion, total, images, latency int64
	cost, billable                                               float64
}

// rollup folds a batch into daily groups, sorted by key so concurrent writers
// (a reload overlaps two) take row locks in the same order.
func rollup(batch []usage.Record) []group {
	m := make(map[groupKey]*group)
	for _, r := range batch {
		ts := r.Timestamp.UTC()
		k := groupKey{
			day:   time.Date(ts.Year(), ts.Month(), ts.Day(), 0, 0, 0, 0, time.UTC),
			keyID: r.KeyID, client: r.Client, team: r.Team, kind: r.Kind, modelOrSvc: r.ModelOrService,
		}
		g := m[k]
		if g == nil {
			g = &group{groupKey: k}
			m[k] = g
		}
		g.requests++
		if r.Status >= 400 {
			g.errors++
		}
		g.prompt += r.PromptTokens
		g.completion += r.CompletionTokens
		g.total += r.TotalTokens
		g.images += r.ImageCount
		g.latency += r.LatencyMs
		g.cost += r.CostUSD
		g.billable += r.BillableUSD
	}
	out := make([]group, 0, len(m))
	for _, g := range m {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return lessKey(out[i].groupKey, out[j].groupKey) })
	return out
}

func lessKey(a, b groupKey) bool {
	if !a.day.Equal(b.day) {
		return a.day.Before(b.day)
	}
	for _, p := range [][2]string{{a.keyID, b.keyID}, {a.client, b.client}, {a.team, b.team}, {a.kind, b.kind}, {a.modelOrSvc, b.modelOrSvc}} {
		if p[0] != p[1] {
			return p[0] < p[1]
		}
	}
	return false
}

// rollupArgs turns groups into the column arrays upsertSQL unnests.
func rollupArgs(gs []group) []any {
	n := len(gs)
	days := make([]time.Time, n)
	keys, clients, teams, kinds, models := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	reqs, errs, prompt, compl, total, images, lat := make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n)
	cost, bill := make([]float64, n), make([]float64, n)
	for i, g := range gs {
		days[i], keys[i], clients[i], teams[i], kinds[i], models[i] = g.day, g.keyID, g.client, g.team, g.kind, g.modelOrSvc
		reqs[i], errs[i], prompt[i], compl[i], total[i], images[i], lat[i] = g.requests, g.errors, g.prompt, g.completion, g.total, g.images, g.latency
		cost[i], bill[i] = g.cost, g.billable
	}
	return []any{days, keys, clients, teams, kinds, models, reqs, errs, prompt, compl, total, images, lat, cost, bill}
}

func (s *Store) upsertSQL() string {
	add := func(c string) string { return c + " = d." + c + " + EXCLUDED." + c }
	return `INSERT INTO ` + s.daily + ` AS d (day, key_id, client, team, kind, model_or_service,
			requests, errors, prompt_tokens, completion_tokens, total_tokens, images, latency_ms, cost_usd, billable_usd)
		SELECT * FROM unnest($1::date[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[],
			$7::bigint[], $8::bigint[], $9::bigint[], $10::bigint[], $11::bigint[], $12::bigint[], $13::bigint[],
			$14::float8[], $15::float8[])
		ON CONFLICT (day, key_id, client, team, kind, model_or_service) DO UPDATE SET ` +
		strings.Join([]string{
			add("requests"), add("errors"), add("prompt_tokens"), add("completion_tokens"), add("total_tokens"),
			add("images"), add("latency_ms"), add("cost_usd"), add("billable_usd"),
		}, ", ")
}

// spill appends batch to the spool, or drops and counts it without one.
func (s *Store) spill(batch []usage.Record) {
	if s.spool == "" {
		s.dropped.Add(int64(len(batch)))
		return
	}
	if err := appendSpool(s.spool, batch); err != nil {
		s.dropped.Add(int64(len(batch)))
		return
	}
	s.spooled.Add(int64(len(batch)))
	s.spoolPending = true
}

func appendSpool(path string, batch []usage.Record) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("open usage spool: %w", err)
	}
	w := bufio.NewWriter(f)
	for _, r := range batch {
		line, err := json.Marshal(r)
		if err != nil {
			continue // a Record always encodes; skip rather than lose the batch
		}
		_, _ = w.Write(append(line, '\n')) // the Flush below reports any write error
	}
	if err := w.Flush(); err != nil {
		_ = f.Close() // the flush error is the one worth reporting
		return fmt.Errorf("write usage spool: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close usage spool: %w", err)
	}
	return nil
}

// importSpool writes the spool into Postgres batch by batch. The spool is
// renamed aside first so new spills start a fresh file; on a failure, the
// batch that failed and everything after it are spilled back, so a record is
// written once. A leftover .importing file (a crash mid-import) is imported
// too and may repeat the batches it had already committed.
func (s *Store) importSpool(ctx context.Context) {
	work := s.spool + ".importing"
	if _, err := os.Stat(work); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(s.spool, work); err != nil {
			s.spoolPending = !errors.Is(err, os.ErrNotExist)
			return
		}
	}
	f, err := os.Open(work)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }() // read-only
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), spoolLineMaxSize)
	batch := make([]usage.Record, 0, s.batch)
	failed := false
	push := func() {
		if len(batch) == 0 {
			return
		}
		if !failed {
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := s.write(wctx, batch)
			cancel()
			if err == nil {
				s.written.Add(int64(len(batch)))
				batch = batch[:0]
				return
			}
			s.writeErrors.Add(1)
			s.downUntil = time.Now().Add(outageBackoff)
			failed = true
		}
		if err := appendSpool(s.spool, batch); err != nil {
			s.dropped.Add(int64(len(batch)))
		}
		batch = batch[:0]
	}
	for sc.Scan() {
		var r usage.Record
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		batch = append(batch, r)
		if len(batch) >= s.batch {
			push()
		}
	}
	push()
	if sc.Err() != nil {
		return // keep the .importing file for the next attempt
	}
	_ = os.Remove(work) // fully written or re-spilled
	s.spoolPending = failed
}

// Totals reads the all-time counters from the daily rollup.
func (s *Store) Totals(ctx context.Context) (usage.Totals, error) {
	t := usage.Totals{ByKey: map[string]usage.Bucket{}, ByClient: map[string]usage.Bucket{}, ByModel: map[string]usage.Bucket{}}
	rows, err := s.pool.Query(ctx, `SELECT key_id, client, kind, model_or_service,
			sum(requests)::bigint, sum(errors)::bigint, sum(prompt_tokens)::bigint, sum(completion_tokens)::bigint,
			sum(total_tokens)::bigint, sum(images)::bigint, sum(latency_ms)::bigint, sum(cost_usd), sum(billable_usd)
		FROM `+s.daily+` GROUP BY 1, 2, 3, 4`)
	if err != nil {
		return t, fmt.Errorf("query usage totals: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, client, kind, model string
		var b usage.Bucket
		if err := rows.Scan(&key, &client, &kind, &model, &b.Requests, &b.Errors, &b.PromptTokens,
			&b.CompletionTokens, &b.TotalTokens, &b.Images, &b.TotalLatencyMs, &b.CostUSD, &b.BillableUSD); err != nil {
			return t, fmt.Errorf("scan usage totals: %w", err)
		}
		if kind == "mcp" {
			b.MCPCalls = b.Requests
		}
		t.Total.Merge(b)
		merge(t.ByKey, key, b)
		if client != "" {
			merge(t.ByClient, client, b)
		}
		if model != "" {
			merge(t.ByModel, model, b)
		}
	}
	if err := rows.Err(); err != nil {
		return t, fmt.Errorf("read usage totals: %w", err)
	}
	return t, nil
}

func merge(m map[string]usage.Bucket, k string, b usage.Bucket) {
	cur := m[k]
	cur.Merge(b)
	m[k] = cur
}

// DailySpend reads billable USD per client per day from since's day onward.
func (s *Store) DailySpend(ctx context.Context, since time.Time) ([]usage.DaySpend, error) {
	rows, err := s.pool.Query(ctx, `SELECT client, day, sum(billable_usd) FROM `+s.daily+`
		WHERE day >= $1::date AND client <> '' GROUP BY 1, 2`, since.UTC())
	if err != nil {
		return nil, fmt.Errorf("query daily spend: %w", err)
	}
	defer rows.Close()
	var out []usage.DaySpend
	for rows.Next() {
		var d usage.DaySpend
		if err := rows.Scan(&d.Client, &d.Day, &d.BillableUSD); err != nil {
			return nil, fmt.Errorf("scan daily spend: %w", err)
		}
		d.Day = time.Date(d.Day.Year(), d.Day.Month(), d.Day.Day(), 0, 0, 0, 0, time.UTC)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read daily spend: %w", err)
	}
	return out, nil
}

// BillingItems groups the raw records for a billing report.
func (s *Store) BillingItems(ctx context.Context, client string, from, to time.Time) ([]billing.LineItem, error) {
	q, args := s.billingSQL(client, from, to)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("query billing items: %w", err)
	}
	defer rows.Close()
	var out []billing.LineItem
	for rows.Next() {
		var it billing.LineItem
		if err := rows.Scan(&it.Client, &it.KeyID, &it.Team, &it.Kind, &it.ModelOrService, &it.Requests, &it.Errors,
			&it.PromptTokens, &it.CompletionTokens, &it.TotalTokens, &it.Images, &it.CostUSD, &it.BillableUSD); err != nil {
			return nil, fmt.Errorf("scan billing items: %w", err)
		}
		if it.Kind == "mcp" {
			it.MCPCalls = it.Requests
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read billing items: %w", err)
	}
	return out, nil
}

// billingSQL builds the report query; the window is [from, to] like the
// in-memory report, and a zero time leaves that side open.
func (s *Store) billingSQL(client string, from, to time.Time) (string, []any) {
	var where []string
	var args []any
	if client != "" {
		args = append(args, client)
		where = append(where, fmt.Sprintf("client = $%d", len(args)))
	}
	if !from.IsZero() {
		args = append(args, from.UTC())
		where = append(where, fmt.Sprintf("ts >= $%d", len(args)))
	}
	if !to.IsZero() {
		args = append(args, to.UTC())
		where = append(where, fmt.Sprintf("ts <= $%d", len(args)))
	}
	q := `SELECT client, key_id, team, kind, model_or_service, count(*), count(*) FILTER (WHERE status >= 400),
			coalesce(sum(prompt_tokens), 0)::bigint, coalesce(sum(completion_tokens), 0)::bigint,
			coalesce(sum(total_tokens), 0)::bigint, coalesce(sum(image_count), 0)::bigint,
			coalesce(sum(cost_usd), 0), coalesce(sum(billable_usd), 0)
		FROM ` + s.raw
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	return q + " GROUP BY 1, 2, 3, 4, 5", args
}

// WritePrometheus adds the writer's counters to /metrics.
func (s *Store) WritePrometheus(b *strings.Builder) {
	b.WriteString("# TYPE ai_gateway_usage_pg_written_total counter\n")
	fmt.Fprintf(b, "ai_gateway_usage_pg_written_total %d\n", s.written.Load())
	b.WriteString("# TYPE ai_gateway_usage_pg_spooled_total counter\n")
	fmt.Fprintf(b, "ai_gateway_usage_pg_spooled_total %d\n", s.spooled.Load())
	b.WriteString("# TYPE ai_gateway_usage_pg_dropped_total counter\n")
	fmt.Fprintf(b, "ai_gateway_usage_pg_dropped_total %d\n", s.dropped.Load())
	b.WriteString("# TYPE ai_gateway_usage_pg_write_errors_total counter\n")
	fmt.Fprintf(b, "ai_gateway_usage_pg_write_errors_total %d\n", s.writeErrors.Load())
	b.WriteString("# TYPE ai_gateway_usage_pg_queue_depth gauge\n")
	fmt.Fprintf(b, "ai_gateway_usage_pg_queue_depth %d\n", len(s.q))
}
