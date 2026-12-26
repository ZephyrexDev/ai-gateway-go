// SPDX-License-Identifier: AGPL-3.0-or-later

package usage

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ZephyrexDev/ai-gateway-go/internal/billing"
)

// Backend persists completed-call records. Append is called once per call,
// outside the tracker's lock; it may block briefly for backpressure but must
// never fail the request it records.
type Backend interface {
	Append(r Record) error
	Close() error
}

// Replayer is a Backend whose whole history is replayed into memory at start
// (the JSONL ledger). The tracker then answers every query from memory.
type Replayer interface {
	Replay(ingest func(Record)) error
}

// Querier is a Backend that answers aggregate questions itself (Postgres), so
// the tracker keeps only running totals in memory and never retains records.
type Querier interface {
	// Totals returns the all-time counters per key, client and model.
	Totals(ctx context.Context) (Totals, error)
	// DailySpend returns billable USD per client per UTC day from since onward.
	DailySpend(ctx context.Context, since time.Time) ([]DaySpend, error)
	// BillingItems returns the report's line items (client, key, team, kind,
	// model groups) for an optional client and [from, to] window; zero times
	// leave that side open.
	BillingItems(ctx context.Context, client string, from, to time.Time) ([]billing.LineItem, error)
}

// MetricsWriter is a Backend that adds its own Prometheus series.
type MetricsWriter interface {
	WritePrometheus(b *strings.Builder)
}

// Totals is the all-time aggregate a Querier seeds the tracker with.
type Totals struct {
	Total    Bucket
	ByKey    map[string]Bucket
	ByClient map[string]Bucket
	ByModel  map[string]Bucket
}

// DaySpend is one client's billable USD on one UTC day.
type DaySpend struct {
	Client      string
	Day         time.Time
	BillableUSD float64
}

// PostgresOptions configures the optional Postgres backend.
type PostgresOptions struct {
	// DSN is a libpq connection string or postgres:// URL. It is read from the
	// environment by the caller and never stored in the config file.
	DSN string
	// Table is the raw record table; the daily rollup is Table+"_daily".
	Table string
	// BatchSize is the most records written in one COPY.
	BatchSize int
	// QueueSize is the in-memory queue between requests and the writer.
	QueueSize int
	// FlushInterval bounds how long a record waits before it is written.
	FlushInterval time.Duration
	// SpoolPath is a JSONL file batches go to while Postgres refuses them;
	// they are re-imported once it answers again.
	SpoolPath string
	// MaxConns caps the connection pool.
	MaxConns int
}

// ErrPostgresNotBuilt is returned when the binary was built without the
// postgres build tag.
var ErrPostgresNotBuilt = errors.New(`usage backend "postgres" is not in this binary; build with -tags postgres`)

// PostgresOpener opens the Postgres backend.
type PostgresOpener func(ctx context.Context, o PostgresOptions) (Backend, error)

var (
	pgMu     sync.Mutex
	pgOpener PostgresOpener
)

// RegisterPostgres installs the Postgres backend. The pgusage package calls it
// from init; it is linked only into binaries built with -tags postgres, so the
// default build stays free of external dependencies.
func RegisterPostgres(open PostgresOpener) {
	pgMu.Lock()
	defer pgMu.Unlock()
	pgOpener = open
}

// PostgresAvailable reports whether this binary carries the Postgres backend.
func PostgresAvailable() bool {
	pgMu.Lock()
	defer pgMu.Unlock()
	return pgOpener != nil
}

// BifrostImportOptions configures a one-time copy of Bifrost's request log
// (its logstore `logs` table) into the Postgres usage store.
type BifrostImportOptions struct {
	// SourceDSN is Bifrost's database; it is read from the environment by the
	// caller and never stored in the config file.
	SourceDSN string
	// SourceTable is Bifrost's log table (default "logs").
	SourceTable string
	// Dest is the usage store the rows go to, as the gateway opens it.
	Dest PostgresOptions
	// BatchSize is the most rows read and written in one transaction.
	BatchSize int
	// DryRun reads and maps every row but writes nothing.
	DryRun bool
}

// BifrostImportReport counts what an import read, wrote and skipped.
type BifrostImportReport struct {
	Read     int64
	Imported int64
	// Skipped counts rows that are not usage: in-flight ("processing") rows and
	// request types with no gateway kind (model lists, files, batches).
	Skipped int64
	// ResumedAfter is the last Bifrost row an earlier import wrote ("" when
	// this run started from the beginning).
	ResumedAfter string
}

// BifrostImporter imports Bifrost's request log.
type BifrostImporter func(ctx context.Context, o BifrostImportOptions) (BifrostImportReport, error)

var bifrostImporter BifrostImporter

// RegisterBifrostImporter installs the Bifrost importer; pgusage calls it from
// init, so it exists only in binaries built with -tags postgres.
func RegisterBifrostImporter(f BifrostImporter) {
	pgMu.Lock()
	defer pgMu.Unlock()
	bifrostImporter = f
}

// ImportBifrost runs the registered Bifrost importer.
func ImportBifrost(ctx context.Context, o BifrostImportOptions) (BifrostImportReport, error) {
	pgMu.Lock()
	f := bifrostImporter
	pgMu.Unlock()
	if f == nil {
		return BifrostImportReport{}, ErrPostgresNotBuilt
	}
	return f(ctx, o)
}

// OpenPostgres opens the registered Postgres backend.
func OpenPostgres(ctx context.Context, o PostgresOptions) (Backend, error) {
	pgMu.Lock()
	open := pgOpener
	pgMu.Unlock()
	if open == nil {
		return nil, ErrPostgresNotBuilt
	}
	return open(ctx, o)
}

// JSONL is the default backend: an append-only JSON-lines ledger replayed
// into memory at start.
type JSONL struct {
	path string
	mu   sync.Mutex
	file *os.File
}

// OpenJSONL opens (creating if needed) the ledger at path for appending.
func OpenJSONL(path string) (*JSONL, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create usage log dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return nil, fmt.Errorf("open usage log %s: %w", path, err)
	}
	return &JSONL{path: path, file: f}, nil
}

// Append writes r as one JSON line.
func (j *JSONL) Append(r Record) error {
	line, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encode usage record: %w", err)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return errors.New("usage ledger is closed")
	}
	if _, err := j.file.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("append usage ledger: %w", err)
	}
	return nil
}

// Replay feeds every parseable line of the ledger to ingest, in file order.
func (j *JSONL) Replay(ingest func(Record)) error {
	return ReplayJSONL(j.path, ingest)
}

// Close closes the ledger file.
func (j *JSONL) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return nil
	}
	err := j.file.Close()
	j.file = nil
	if err != nil {
		return fmt.Errorf("close usage ledger: %w", err)
	}
	return nil
}

// ReplayJSONL feeds every parseable record line of the file at path to ingest.
// A missing file is an empty ledger; unparseable lines are skipped.
func ReplayJSONL(path string, ingest func(Record)) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open usage ledger %s: %w", path, err)
	}
	defer func() { _ = f.Close() }() // read-only; a close error loses nothing
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec Record
		if json.Unmarshal([]byte(line), &rec) == nil {
			ingest(rec)
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan usage ledger %s: %w", path, err)
	}
	return nil
}
