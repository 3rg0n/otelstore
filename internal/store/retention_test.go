package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"os"
	"strings"
	"sync"
	"testing"

	otlpcommonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	otlptracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
)

// fileStore opens a fresh on-disk store (retention behaviour differs from
// :memory:, which never has a file to shrink).
func fileStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := t.TempDir() + "/retention.db"
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.InitSchema(context.Background()); err != nil {
		t.Fatalf("InitSchema: %v", err)
	}
	return st, path
}

// insertBulkSpans inserts n spans with start times 1..n. Trace IDs are spread
// pseudo-randomly (as real 128-bit IDs are) so the trace_id indexes fragment
// the way they do in production, rather than filling pages in order.
func insertBulkSpans(t *testing.T, st *Store, n int) {
	t.Helper()
	const chunk = 2000
	pad := strings.Repeat("x", 200)
	for base := 0; base < n; base += chunk {
		spans := make([]*otlptracev1.Span, 0, chunk)
		for i := base; i < base+chunk && i < n; i++ {
			tid := make([]byte, 16)
			binary.BigEndian.PutUint64(tid, uint64(i)*0x9E3779B97F4A7C15)
			binary.BigEndian.PutUint64(tid[8:], uint64(i))
			sid := make([]byte, 8)
			binary.BigEndian.PutUint64(sid, uint64(i)+1)
			spans = append(spans, &otlptracev1.Span{
				TraceId:           tid,
				SpanId:            sid,
				Name:              "op",
				StartTimeUnixNano: uint64(i + 1),
				EndTimeUnixNano:   uint64(i + 2),
				Attributes: []*otlpcommonv1.KeyValue{
					{Key: "run_id", Value: &otlpcommonv1.AnyValue{Value: &otlpcommonv1.AnyValue_StringValue{StringValue: "R1"}}},
					{Key: "pad", Value: &otlpcommonv1.AnyValue{Value: &otlpcommonv1.AnyValue_StringValue{StringValue: pad}}},
				},
			})
		}
		if err := st.InsertSpans(context.Background(), spans, nil, nil); err != nil {
			t.Fatalf("InsertSpans: %v", err)
		}
	}
}

func countRows(t *testing.T, st *Store, table string) int64 {
	t.Helper()
	var q string
	switch table {
	case "spans":
		q = "SELECT COUNT(*) FROM spans"
	case "logs":
		q = "SELECT COUNT(*) FROM logs"
	default:
		t.Fatalf("countRows: unknown table %q", table)
	}
	var n int64
	if err := st.db.QueryRow(q).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func pragmaInt(t *testing.T, st *Store, pragma string) int64 {
	t.Helper()
	var q string
	switch pragma {
	case "freelist_count":
		q = "PRAGMA freelist_count"
	case "page_count":
		q = "PRAGMA page_count"
	case "auto_vacuum":
		q = "PRAGMA auto_vacuum"
	default:
		t.Fatalf("pragmaInt: unknown pragma %q", pragma)
	}
	var n int64
	if err := st.db.QueryRow(q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", pragma, err)
	}
	return n
}

// Regression: DBSize used page_count, which a DELETE never lowers, so
// EnforceMaxSize could not observe progress and evicted every row once the
// database crossed the cap. It must stop as soon as the in-use size is under.
func TestEnforceMaxSizeStopsAtCap(t *testing.T) {
	ctx := context.Background()
	st, _ := fileStore(t)

	const n = 20000
	insertBulkSpans(t, st, n)

	before, err := st.DBSize(ctx)
	if err != nil {
		t.Fatalf("DBSize: %v", err)
	}
	limit := before * 7 / 10 // keep ~70%

	deleted, err := st.EnforceMaxSize(ctx, limit)
	if err != nil {
		t.Fatalf("EnforceMaxSize: %v", err)
	}
	after, err := st.DBSize(ctx)
	if err != nil {
		t.Fatalf("DBSize: %v", err)
	}
	remaining := countRows(t, st, "spans")

	if after > limit {
		t.Errorf("still over cap: after=%d limit=%d", after, limit)
	}
	if deleted == 0 || remaining == 0 {
		t.Fatalf("deleted=%d remaining=%d; want some rows evicted and some kept", deleted, remaining)
	}
	// FIFO accounting: deleted + remaining must cover every inserted row.
	if deleted+remaining != n {
		t.Errorf("deleted(%d)+remaining(%d) != inserted(%d)", deleted, remaining, n)
	}
	// Trimming to ~70% of the bytes must not throw away anywhere near
	// everything. Allow generous slack for index pages that free unevenly.
	if remaining < n/3 {
		t.Errorf("over-evicted: kept %d of %d rows for a 70%% cap", remaining, n)
	}

	// The survivors are the newest rows (FIFO by start_ns).
	var oldest int64
	if err := st.db.QueryRow("SELECT MIN(start_ns) FROM spans").Scan(&oldest); err != nil {
		t.Fatalf("min start_ns: %v", err)
	}
	if oldest != deleted+1 {
		t.Errorf("oldest surviving start_ns=%d, want %d (strict FIFO)", oldest, deleted+1)
	}

	// Already under the cap: a second pass is a no-op.
	if again, err := st.EnforceMaxSize(ctx, limit); err != nil || again != 0 {
		t.Errorf("second EnforceMaxSize = (%d, %v), want (0, nil)", again, err)
	}
}

// New database files are created with incremental auto-vacuum, and retention
// hands the freed pages back, so the file actually shrinks.
func TestRetentionReclaimsFileSpace(t *testing.T) {
	ctx := context.Background()
	st, path := fileStore(t)

	if mode := pragmaInt(t, st, "auto_vacuum"); mode != 2 {
		t.Fatalf("auto_vacuum = %d, want 2 (INCREMENTAL) on a new file", mode)
	}

	insertBulkSpans(t, st, 10000)
	pagesBefore := pragmaInt(t, st, "page_count")

	deleted, err := st.DeleteBefore(ctx, 9001) // drop 9000 of 10000
	if err != nil {
		t.Fatalf("DeleteBefore: %v", err)
	}
	if deleted != 9000 {
		t.Fatalf("DeleteBefore deleted %d, want 9000", deleted)
	}

	if free := pragmaInt(t, st, "freelist_count"); free != 0 {
		t.Errorf("freelist_count = %d after retention, want 0 (pages reclaimed)", free)
	}
	pagesAfter := pragmaInt(t, st, "page_count")
	if pagesAfter*2 > pagesBefore {
		t.Errorf("page_count %d -> %d: expected the database to shrink by more than half", pagesBefore, pagesAfter)
	}

	// The main file itself shrinks, and the WAL is truncated rather than left
	// holding the reclaimed pages (which made total disk use go *up*).
	if wal, err := os.Stat(path + "-wal"); err == nil && wal.Size() > 0 {
		t.Errorf("-wal is %d bytes after retention, want 0 (truncated)", wal.Size())
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	var pageSize int64
	if err := st.db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatalf("page_size: %v", err)
	}
	if fi.Size() > pagesAfter*pageSize {
		t.Errorf("file is %d bytes, want <= %d (page_count*page_size)", fi.Size(), pagesAfter*pageSize)
	}
}

// busy_timeout and synchronous are per-connection; the pool opens connections
// on demand, so each one must get them, not only the first.
func TestEveryPooledConnectionGetsPragmas(t *testing.T) {
	ctx := context.Background()
	st, _ := fileStore(t)

	const n = 4
	conns := make([]*sql.Conn, 0, n)
	for i := 0; i < n; i++ {
		c, err := st.db.Conn(ctx) // held open, so each is a distinct connection
		if err != nil {
			t.Fatalf("Conn: %v", err)
		}
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()

	for i, c := range conns {
		var busy, syncMode int
		var journal string
		if err := c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busy); err != nil {
			t.Fatalf("conn %d busy_timeout: %v", i, err)
		}
		if err := c.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
			t.Fatalf("conn %d synchronous: %v", i, err)
		}
		if err := c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
			t.Fatalf("conn %d journal_mode: %v", i, err)
		}
		if busy != 5000 || syncMode != 1 || journal != "wal" {
			t.Errorf("conn %d: busy_timeout=%d synchronous=%d journal_mode=%s, want 5000/1(NORMAL)/wal", i, busy, syncMode, journal)
		}
	}
}

// Concurrent ingest while the retention sweeper runs must wait on the write
// lock, not fail. Before the pragmas were per-connection, most batches here
// returned "database is locked (SQLITE_BUSY)".
func TestConcurrentIngestDuringRetention(t *testing.T) {
	ctx := context.Background()
	st, _ := fileStore(t)
	insertBulkSpans(t, st, 2000)

	const writers, batches = 6, 15
	var wg sync.WaitGroup
	errs := make(chan error, writers*batches+64)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for b := 0; b < batches; b++ {
				spans := make([]*otlptracev1.Span, 0, 200)
				for i := 0; i < 200; i++ {
					tid := make([]byte, 16)
					binary.BigEndian.PutUint64(tid, uint64(w+1)<<40|uint64(b)<<20|uint64(i))
					spans = append(spans, &otlptracev1.Span{
						TraceId: tid, SpanId: []byte{1, 2, 3, 4, 5, 6, 7, byte(i)},
						Name: "c", StartTimeUnixNano: uint64(10_000 + b), EndTimeUnixNano: uint64(10_001 + b),
					})
				}
				if err := st.InsertSpans(ctx, spans, nil, nil); err != nil {
					errs <- err
				}
			}
		}(w)
	}

	stop := make(chan struct{})
	var retErr error
	var rwg sync.WaitGroup
	rwg.Add(1)
	go func() {
		defer rwg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := st.DeleteBefore(ctx, 500); err != nil && retErr == nil {
				retErr = err
			}
			if _, err := st.EnforceMaxSize(ctx, 1<<20); err != nil && retErr == nil {
				retErr = err
			}
		}
	}()

	wg.Wait()
	close(stop)
	rwg.Wait()
	close(errs)

	var failed int
	var first error
	for err := range errs {
		if first == nil {
			first = err
		}
		failed++
	}
	if failed > 0 {
		t.Errorf("%d of %d ingest batches failed; first: %v", failed, writers*batches, first)
	}
	if retErr != nil {
		t.Errorf("retention failed under concurrent ingest: %v", retErr)
	}
}

// Every hot read path and both retention paths must be served by an index in
// the order the query asks for: no full-table scan and no temp B-tree sort.
// The SQL here mirrors the literals in store.go; keep them in sync.
func TestHotQueriesUseIndexesWithoutSort(t *testing.T) {
	ctx := context.Background()
	st, _ := fileStore(t)
	insertBulkSpans(t, st, 100)

	queries := []struct {
		name string
		sql  string
		args []any
	}{
		{"spans by trace_id", "SELECT * FROM spans WHERE trace_id = ? ORDER BY start_ns LIMIT ?", []any{"x", 10}},
		{"spans by run_id", "SELECT * FROM spans WHERE run_id = ? ORDER BY start_ns LIMIT ?", []any{"x", 10}},
		{"spans by job_id", "SELECT * FROM spans WHERE job_id = ? ORDER BY start_ns LIMIT ?", []any{"x", 10}},
		{"logs by trace_id", "SELECT * FROM logs WHERE trace_id = ? ORDER BY time_ns LIMIT ?", []any{"x", 10}},
		{"logs by run_id", "SELECT * FROM logs WHERE run_id = ? ORDER BY time_ns LIMIT ?", []any{"x", 10}},
		{"logs by job_id", "SELECT * FROM logs WHERE job_id = ? ORDER BY time_ns LIMIT ?", []any{"x", 10}},
		{"logs by event_name", "SELECT * FROM logs WHERE 1=1 AND event_name = ? ORDER BY time_ns LIMIT ?", []any{"x", 10}},
		{"logs unfiltered", "SELECT * FROM logs WHERE 1=1 ORDER BY time_ns LIMIT ?", []any{10}},
		{"metrics by name", "SELECT * FROM metrics WHERE name = ? ORDER BY time_ns LIMIT ?", []any{"x", 10}},
		{"age retention spans", "DELETE FROM spans WHERE start_ns < ?", []any{1}},
		{"age retention logs", "DELETE FROM logs WHERE time_ns < ?", []any{1}},
		{"age retention metrics", "DELETE FROM metrics WHERE time_ns < ?", []any{1}},
		{"size eviction spans", "SELECT rowid FROM spans ORDER BY start_ns LIMIT ?", []any{10}},
		{"size eviction logs", "SELECT rowid FROM logs ORDER BY time_ns LIMIT ?", []any{10}},
		{"size eviction metrics", "SELECT rowid FROM metrics ORDER BY time_ns LIMIT ?", []any{10}},
	}

	for _, q := range queries {
		t.Run(q.name, func(t *testing.T) {
			// #nosec G202 -- test-only: prefixes a fixed literal to fixed literals.
			rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q.sql, q.args...)
			if err != nil {
				t.Fatalf("explain: %v", err)
			}
			defer rows.Close()
			var plan []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan: %v", err)
				}
				plan = append(plan, detail)
			}
			joined := strings.Join(plan, " | ")
			if strings.Contains(joined, "TEMP B-TREE") {
				t.Errorf("plan sorts in a temp B-tree: %s", joined)
			}
			if !strings.Contains(joined, "INDEX") {
				t.Errorf("plan uses no index: %s", joined)
			}
		})
	}
}

// Databases from earlier releases carry single-column indexes that the
// composite ones supersede; InitSchema must drop them on upgrade.
func TestInitSchemaDropsSupersededIndexes(t *testing.T) {
	ctx := context.Background()
	st, _ := fileStore(t)

	legacy := []string{
		"CREATE INDEX idx_spans_trace_id ON spans(trace_id)",
		"CREATE INDEX idx_spans_run_id ON spans(run_id)",
		"CREATE INDEX idx_spans_job_id ON spans(job_id)",
		"CREATE INDEX idx_logs_run_id ON logs(run_id)",
		"CREATE INDEX idx_logs_job_id ON logs(job_id)",
		"CREATE INDEX idx_logs_trace_id ON logs(trace_id)",
		"CREATE INDEX idx_logs_event_name ON logs(event_name)",
		"CREATE INDEX idx_metrics_name ON metrics(name)",
	}
	for _, q := range legacy {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	if err := st.InitSchema(ctx); err != nil {
		t.Fatalf("InitSchema (upgrade): %v", err)
	}

	rows, err := st.db.Query("SELECT name FROM sqlite_master WHERE type = 'index' AND name LIKE 'idx_%'")
	if err != nil {
		t.Fatalf("list indexes: %v", err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		have[name] = true
	}
	for _, q := range legacy {
		name := strings.Fields(q)[2]
		if have[name] {
			t.Errorf("superseded index %s still present after InitSchema", name)
		}
	}
	for _, want := range []string{"idx_spans_trace_start", "idx_spans_start_ns", "idx_logs_event_time", "idx_metrics_name_time", "idx_metrics_time_ns"} {
		if !have[want] {
			t.Errorf("index %s missing after InitSchema", want)
		}
	}
}
