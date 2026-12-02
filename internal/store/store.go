package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/3rg0n/otelstore/internal/redact"

	otlpcommonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	otplogsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	otlpmetricsv1 "go.opentelemetry.io/proto/otlp/metrics/v1"
	otlpresourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
	otlptracev1 "go.opentelemetry.io/proto/otlp/trace/v1"
)

// Store is a SQLite-backed OTLP telemetry store.
type Store struct {
	db *sql.DB
	// redactor is nil unless the operator configured redaction rules. The store
	// applies it to merged attributes without interpreting any key itself — the
	// key names come entirely from operator config, keeping the store generic.
	redactor *redact.Redactor
}

// SetRedactor installs an attribute redactor, applied to every merged attribute
// map at ingest before anything is persisted. A nil redactor disables redaction.
// Call it during setup, before serving: it is not safe against concurrent
// ingest.
func (s *Store) SetRedactor(r *redact.Redactor) {
	s.redactor = r
}

// MemoryPath is the sentinel path that selects an ephemeral in-memory database.
const MemoryPath = ":memory:"

// ErrDBPathURI rejects a SQLite URI-form path. The driver accepts
// "file:...?_pragma=..." and would apply those pragmas, so a URI in -db-path is
// a way to reconfigure the database engine through what is documented as a
// plain filename. Operators supply this flag, so this is defense-in-depth for
// the case where the launch config is less trusted than the operator (a
// supervisor unit, container arg, or orchestration template someone else can
// edit) — not a fix for an attacker-facing input.
var ErrDBPathURI = errors.New("db path must be a plain file path or " + MemoryPath + ", not a URI")

// validateDBPath accepts ":memory:" or a plain filesystem path, rejecting
// URI-form paths. It returns the path to hand the driver.
func validateDBPath(path string) (string, error) {
	if path == MemoryPath {
		return path, nil
	}
	if path == "" {
		return "", errors.New("db path is empty")
	}
	// The driver treats a "file:" prefix as a URI; anything with a scheme-like
	// prefix or an embedded query string is rejected rather than silently
	// reinterpreted.
	//
	// Both checks run on the raw input and on the cleaned path that is actually
	// handed to the driver: on Unix, filepath.Clean turns "./file::memory:" into
	// "file::memory:", and "./:memory:" into ":memory:", either of which the
	// driver would reinterpret (the first as a URI opening a private in-memory
	// database per pooled connection, unpinned).
	cleaned := filepath.Clean(path)
	if strings.Contains(path, "?") ||
		strings.HasPrefix(strings.ToLower(path), "file:") ||
		strings.HasPrefix(strings.ToLower(cleaned), "file:") ||
		cleaned == MemoryPath {
		return "", ErrDBPathURI
	}
	return cleaned, nil
}

// Open opens or creates a SQLite database at the given path.
// If path is ":memory:", an in-memory database is used. Any other value must be
// a plain filesystem path — see validateDBPath.
func Open(path string) (*Store, error) {
	path, err := validateDBPath(path)
	if err != nil {
		return nil, err
	}

	if path != MemoryPath {
		if err := bootstrapFile(path); err != nil {
			return nil, err
		}
	}

	db, err := sql.Open("sqlite", dsnFor(path))
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Test connection
	if err := db.Ping(); err != nil {
		if closeErr := db.Close(); closeErr != nil {
			// Close failed; log and continue with original error
			_ = closeErr
		}
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	if path == MemoryPath {
		// Each connection to a plain ":memory:" DSN gets its own private
		// database, so a second pooled connection sees no schema at all
		// ("no such table: spans"). Sequential use never notices — the pool
		// hands back the one connection — but concurrent ingest opens a second
		// and fails. Pin the pool to one connection so an in-memory run behaves
		// like a single database. (The alternative, a shared-cache URI, is
		// exactly the URI form validateDBPath rejects.)
		db.SetMaxOpenConns(1)
	}

	return &Store{db: db}, nil
}

// connPragmas are applied by the driver to every connection it opens, not
// once on whichever pooled connection happens to run an Exec: busy_timeout and
// synchronous are per-connection settings, and setting them with db.Exec left
// every later pooled connection with busy_timeout=0, so concurrent ingest and
// retention failed at once with SQLITE_BUSY instead of waiting.
//
//   - busy_timeout: wait up to 5 s for a competing writer.
//   - journal_mode=WAL + synchronous=NORMAL: concurrent reads while ingesting,
//     and far fewer fsyncs. Batches are still transaction-wrapped in Insert*.
//
// Only settings that are cheap to repeat belong here. auto_vacuum does not:
// setting it compiles to a write transaction, so on every new pooled
// connection even a read-only query would queue behind writers (see
// bootstrapFile).
const connPragmas = "?_pragma=busy_timeout(5000)" +
	"&_pragma=journal_mode(WAL)" +
	"&_pragma=synchronous(NORMAL)"

// bootstrapPragmas run once per Open, on a throwaway connection, before the
// pool exists. auto_vacuum=INCREMENTAL lets retention hand freed pages back to
// the OS (see reclaim), but SQLite only honours it before page 1 is written —
// switching to WAL or creating the first table locks the mode in — so it must
// precede journal_mode on the very first connection to a new file (the driver
// applies auto_vacuum before journal_mode). On an existing file it is a no-op:
// the file keeps its mode (a one-off VACUUM converts it) and reuses freed
// pages in place.
const bootstrapPragmas = "?_pragma=busy_timeout(5000)" +
	"&_pragma=auto_vacuum(INCREMENTAL)" +
	"&_pragma=journal_mode(WAL)"

// dsnFor builds the driver DSN for a path that validateDBPath has already
// accepted. That validation rejects any "?" and any "file:" prefix (raw or
// cleaned), so the only query string the driver ever sees is connPragmas, a
// constant — operator input still cannot reconfigure the engine. :memory: gets
// no pragmas (WAL doesn't apply, and its pool is pinned to one connection).
func dsnFor(path string) string {
	if path == MemoryPath {
		return path
	}
	return path + connPragmas
}

// bootstrapFile creates (or opens) the database file once with
// bootstrapPragmas so a new file is born with incremental auto-vacuum and WAL.
func bootstrapFile(path string) error {
	db, err := sql.Open("sqlite", path+bootstrapPragmas)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return fmt.Errorf("failed to initialise database: %w", err)
	}
	return nil
}

// InitSchema creates the spans and logs tables.
func (s *Store) InitSchema(ctx context.Context) error {
	spansSchema := `
	CREATE TABLE IF NOT EXISTS spans (
		trace_id TEXT NOT NULL,
		span_id TEXT NOT NULL,
		parent_span_id TEXT,
		name TEXT NOT NULL,
		kind INTEGER DEFAULT 0,
		start_ns INTEGER NOT NULL,
		end_ns INTEGER NOT NULL,
		status_code INTEGER DEFAULT 0,
		status_message TEXT,
		run_id TEXT,
		job_id TEXT,
		attributes TEXT,
		events TEXT,
		PRIMARY KEY (trace_id, span_id)
	);
	CREATE INDEX IF NOT EXISTS idx_spans_trace_start ON spans(trace_id, start_ns);
	CREATE INDEX IF NOT EXISTS idx_spans_run_start ON spans(run_id, start_ns);
	CREATE INDEX IF NOT EXISTS idx_spans_job_start ON spans(job_id, start_ns);
	CREATE INDEX IF NOT EXISTS idx_spans_start_ns ON spans(start_ns);
	`

	logsSchema := `
	CREATE TABLE IF NOT EXISTS logs (
		trace_id TEXT,
		span_id TEXT,
		time_ns INTEGER NOT NULL,
		severity_number INTEGER,
		severity_text TEXT,
		body TEXT,
		run_id TEXT,
		job_id TEXT,
		event_name TEXT,
		attributes TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_logs_run_time ON logs(run_id, time_ns);
	CREATE INDEX IF NOT EXISTS idx_logs_job_time ON logs(job_id, time_ns);
	CREATE INDEX IF NOT EXISTS idx_logs_trace_time ON logs(trace_id, time_ns);
	CREATE INDEX IF NOT EXISTS idx_logs_event_time ON logs(event_name, time_ns);
	CREATE INDEX IF NOT EXISTS idx_logs_time_ns ON logs(time_ns);
	`

	metricsSchema := `
	CREATE TABLE IF NOT EXISTS metrics (
		name TEXT NOT NULL,
		value_double REAL NOT NULL,
		time_ns INTEGER NOT NULL,
		run_id TEXT,
		job_id TEXT,
		attributes TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_metrics_name_time ON metrics(name, time_ns);
	CREATE INDEX IF NOT EXISTS idx_metrics_run_id ON metrics(run_id);
	CREATE INDEX IF NOT EXISTS idx_metrics_job_id ON metrics(job_id);
	CREATE INDEX IF NOT EXISTS idx_metrics_time_ns ON metrics(time_ns);
	`

	// Single-column indexes from earlier releases. Each is a strict prefix of
	// a composite index above (which also serves the ORDER BY without a temp
	// sort), so keeping them would only cost write amplification and disk.
	legacyIndexes := `
	DROP INDEX IF EXISTS idx_spans_trace_id;
	DROP INDEX IF EXISTS idx_spans_run_id;
	DROP INDEX IF EXISTS idx_spans_job_id;
	DROP INDEX IF EXISTS idx_logs_run_id;
	DROP INDEX IF EXISTS idx_logs_job_id;
	DROP INDEX IF EXISTS idx_logs_trace_id;
	DROP INDEX IF EXISTS idx_logs_event_name;
	DROP INDEX IF EXISTS idx_metrics_name;
	`

	if _, err := s.db.ExecContext(ctx, spansSchema); err != nil {
		return fmt.Errorf("failed to create spans table: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, logsSchema); err != nil {
		return fmt.Errorf("failed to create logs table: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, metricsSchema); err != nil {
		return fmt.Errorf("failed to create metrics table: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, legacyIndexes); err != nil {
		return fmt.Errorf("failed to drop superseded indexes: %w", err)
	}

	return nil
}

// convertAnyValue converts a protobuf AnyValue to a Go value.
// Handles string, bool, int64, double types; defaults to string for unknown types.
func convertAnyValue(av *otlpcommonv1.AnyValue) any {
	if av == nil {
		return nil
	}

	switch v := av.Value.(type) {
	case *otlpcommonv1.AnyValue_StringValue:
		return v.StringValue
	case *otlpcommonv1.AnyValue_BoolValue:
		return v.BoolValue
	case *otlpcommonv1.AnyValue_IntValue:
		return v.IntValue
	case *otlpcommonv1.AnyValue_DoubleValue:
		return v.DoubleValue
	case *otlpcommonv1.AnyValue_ArrayValue:
		if v.ArrayValue == nil {
			return []any{}
		}
		result := make([]any, len(v.ArrayValue.Values))
		for i, val := range v.ArrayValue.Values {
			result[i] = convertAnyValue(val)
		}
		return result
	case *otlpcommonv1.AnyValue_KvlistValue:
		if v.KvlistValue == nil {
			return map[string]any{}
		}
		result := make(map[string]any)
		for _, kv := range v.KvlistValue.Values {
			result[kv.Key] = convertAnyValue(kv.Value)
		}
		return result
	default:
		return fmt.Sprintf("%v", v)
	}
}

// mergeAttributes merges resource, scope, and span attributes.
// Span attributes take precedence, then scope, then resource.
func mergeAttributes(
	resource *otlpresourcev1.Resource,
	scope *otlpcommonv1.InstrumentationScope,
	spanAttrs []*otlpcommonv1.KeyValue,
) map[string]any {
	merged := make(map[string]any)

	// Start with resource attributes
	if resource != nil && resource.Attributes != nil {
		for _, kv := range resource.Attributes {
			merged[kv.Key] = convertAnyValue(kv.Value)
		}
	}

	// Merge scope attributes (override resource)
	if scope != nil && scope.Attributes != nil {
		for _, kv := range scope.Attributes {
			merged[kv.Key] = convertAnyValue(kv.Value)
		}
	}

	// Merge span attributes (override both)
	for _, kv := range spanAttrs {
		merged[kv.Key] = convertAnyValue(kv.Value)
	}

	return merged
}

// mergedAttrs merges resource/scope/record attributes and applies redaction.
// Every record-level insert path goes through it, so a new signal cannot
// accidentally skip redaction by calling mergeAttributes directly. Span *events*
// carry their own nested attribute map that is not merged with resource/scope;
// InsertSpans applies the redactor to those separately.
//
// Redaction runs before extractMetadata deliberately: run_id/job_id are promoted
// to indexed columns, so extracting first would copy an unredacted value into a
// column and defeat the redaction for any operator who chose to redact a
// correlation key.
func (s *Store) mergedAttrs(
	resource *otlpresourcev1.Resource,
	scope *otlpcommonv1.InstrumentationScope,
	recordAttrs []*otlpcommonv1.KeyValue,
) map[string]any {
	attrs := mergeAttributes(resource, scope, recordAttrs)
	s.redactor.Apply(attrs)
	return attrs
}

// extractMetadata extracts run_id and job_id from attributes.
func extractMetadata(attrs map[string]any) (runID, jobID string) {
	if v, ok := attrs["run_id"]; ok {
		if s, ok := v.(string); ok {
			runID = s
		}
	}
	if v, ok := attrs["job_id"]; ok {
		if s, ok := v.(string); ok {
			jobID = s
		}
	}
	return runID, jobID
}

// InsertSpans inserts OTLP spans into the store.
func (s *Store) InsertSpans(
	ctx context.Context,
	spans []*otlptracev1.Span,
	resource *otlpresourcev1.Resource,
	scope *otlpcommonv1.InstrumentationScope,
) error {
	if len(spans) == 0 {
		return nil
	}

	// One transaction for the whole batch: without this, each INSERT is its own
	// implicit transaction with an fsync — the difference between hundreds and
	// tens of thousands of spans/sec.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after a successful Commit

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO spans (
			trace_id, span_id, parent_span_id, name, kind,
			start_ns, end_ns, status_code, status_message,
			run_id, job_id, attributes, events
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("failed to prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, span := range spans {
		// Merge attributes
		attrs := s.mergedAttrs(resource, scope, span.Attributes)
		runID, jobID := extractMetadata(attrs)

		// Hex-encode trace/span IDs
		traceID := hex.EncodeToString(span.TraceId)
		spanID := hex.EncodeToString(span.SpanId)
		parentSpanID := ""
		if len(span.ParentSpanId) > 0 {
			parentSpanID = hex.EncodeToString(span.ParentSpanId)
		}

		// Marshal attributes
		attrsJSON, err := json.Marshal(attrs)
		if err != nil {
			return fmt.Errorf("failed to marshal attributes: %w", err)
		}

		// Marshal events
		var eventsJSON []byte
		if len(span.Events) > 0 {
			events := make([]map[string]any, len(span.Events))
			for i, evt := range span.Events {
				eventAttrs := make(map[string]any)
				for _, kv := range evt.Attributes {
					eventAttrs[kv.Key] = convertAnyValue(kv.Value)
				}
				// Event attributes are a second, nested attribute map on the same
				// span, so they need redaction too — they are not merged with
				// resource/scope, hence the direct Apply rather than mergedAttrs.
				// An exporter that puts a prompt on a span event rather than the
				// span would otherwise bypass redaction entirely.
				s.redactor.Apply(eventAttrs)
				events[i] = map[string]any{
					"name":       evt.Name,
					"time_ns":    evt.TimeUnixNano,
					"attributes": eventAttrs,
				}
			}
			eventsJSON, _ = json.Marshal(events)
		}

		statusCode := 0
		statusMessage := ""
		if span.Status != nil {
			statusCode = int(span.Status.Code)
			statusMessage = span.Status.Message
		}

		_, err = stmt.ExecContext(ctx,
			traceID, spanID, parentSpanID, span.Name, span.Kind,
			span.StartTimeUnixNano, span.EndTimeUnixNano,
			statusCode, statusMessage,
			runID, jobID, string(attrsJSON), string(eventsJSON),
		)
		if err != nil {
			return fmt.Errorf("failed to insert span: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit spans: %w", err)
	}
	return nil
}

// InsertLogs inserts OTLP logs into the store.
func (s *Store) InsertLogs(
	ctx context.Context,
	logs []*otplogsv1.LogRecord,
	resource *otlpresourcev1.Resource,
	scope *otlpcommonv1.InstrumentationScope,
) error {
	if len(logs) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO logs (
			trace_id, span_id, time_ns, severity_number, severity_text,
			body, run_id, job_id, event_name, attributes
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("failed to prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, log := range logs {
		// Merge attributes
		attrs := s.mergedAttrs(resource, scope, log.Attributes)
		runID, jobID := extractMetadata(attrs)

		// In OpenTelemetry an "event" is a log record carrying an event.name.
		// Promote it to a column so events are directly queryable by name.
		eventName := ""
		if v, ok := attrs["event.name"]; ok {
			if s, ok := v.(string); ok {
				eventName = s
			}
		}

		// Hex-encode trace/span IDs
		traceID := ""
		if len(log.TraceId) > 0 {
			traceID = hex.EncodeToString(log.TraceId)
		}
		spanID := ""
		if len(log.SpanId) > 0 {
			spanID = hex.EncodeToString(log.SpanId)
		}

		// Marshal attributes
		attrsJSON, err := json.Marshal(attrs)
		if err != nil {
			return fmt.Errorf("failed to marshal attributes: %w", err)
		}

		// Get body text
		body := ""
		if log.Body != nil {
			bodyVal := convertAnyValue(log.Body)
			if s, ok := bodyVal.(string); ok {
				body = s
			}
		}

		_, err = stmt.ExecContext(ctx,
			traceID, spanID, log.TimeUnixNano,
			log.SeverityNumber, log.SeverityText,
			body, runID, jobID, eventName, string(attrsJSON),
		)
		if err != nil {
			return fmt.Errorf("failed to insert log: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit logs: %w", err)
	}
	return nil
}

// InsertMetrics inserts OTLP metrics into the store.
func (s *Store) InsertMetrics(
	ctx context.Context,
	metrics []*otlpmetricsv1.Metric,
	resource *otlpresourcev1.Resource,
	scope *otlpcommonv1.InstrumentationScope,
) error {
	if len(metrics) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO metrics (
			name, value_double, time_ns, run_id, job_id, attributes
		) VALUES (?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("failed to prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, metric := range metrics {
		metricName := metric.GetName()

		// Handle Gauge
		if gauge := metric.GetGauge(); gauge != nil {
			for _, dp := range gauge.GetDataPoints() {
				valueDouble := extractDoubleValue(dp)
				attrs := s.mergedAttrs(resource, scope, dp.GetAttributes())
				runID, jobID := extractMetadata(attrs)

				attrsJSON, err := json.Marshal(attrs)
				if err != nil {
					return fmt.Errorf("failed to marshal attributes: %w", err)
				}

				_, err = stmt.ExecContext(ctx,
					metricName, valueDouble, dp.GetTimeUnixNano(),
					runID, jobID, string(attrsJSON),
				)
				if err != nil {
					return fmt.Errorf("failed to insert metric: %w", err)
				}
			}
			continue
		}

		// Handle Sum
		if sum := metric.GetSum(); sum != nil {
			for _, dp := range sum.GetDataPoints() {
				valueDouble := extractDoubleValue(dp)
				attrs := s.mergedAttrs(resource, scope, dp.GetAttributes())
				runID, jobID := extractMetadata(attrs)

				attrsJSON, err := json.Marshal(attrs)
				if err != nil {
					return fmt.Errorf("failed to marshal attributes: %w", err)
				}

				_, err = stmt.ExecContext(ctx,
					metricName, valueDouble, dp.GetTimeUnixNano(),
					runID, jobID, string(attrsJSON),
				)
				if err != nil {
					return fmt.Errorf("failed to insert metric: %w", err)
				}
			}
			continue
		}

		// Skip unsupported metric types (Histogram, Exponential Histogram, Summary)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit metrics: %w", err)
	}
	return nil
}

// extractDoubleValue extracts a double value from a NumberDataPoint.
// For double points, uses AsDouble(). For int points, converts to float64.
func extractDoubleValue(dp *otlpmetricsv1.NumberDataPoint) float64 {
	if dp == nil {
		return 0.0
	}
	if doubleVal, ok := dp.Value.(*otlpmetricsv1.NumberDataPoint_AsDouble); ok {
		return doubleVal.AsDouble
	}
	if intVal, ok := dp.Value.(*otlpmetricsv1.NumberDataPoint_AsInt); ok {
		return float64(intVal.AsInt)
	}
	return 0.0
}

// QueryByKey queries spans and logs by a specific key.
// key must be one of: trace_id, run_id, job_id
func (s *Store) QueryByKey(
	ctx context.Context,
	key string,
	value string,
	limit int,
) (spans []map[string]any, logs []map[string]any, err error) {

	if limit <= 0 {
		limit = 1000
	}
	if limit > 10000 {
		limit = 10000
	}

	// Query spans using static queries per key (avoids gosec G201)
	var spansQuery string
	switch key {
	case "trace_id":
		spansQuery = "SELECT * FROM spans WHERE trace_id = ? ORDER BY start_ns LIMIT ?"
	case "run_id":
		spansQuery = "SELECT * FROM spans WHERE run_id = ? ORDER BY start_ns LIMIT ?"
	case "job_id":
		spansQuery = "SELECT * FROM spans WHERE job_id = ? ORDER BY start_ns LIMIT ?"
	default:
		return nil, nil, fmt.Errorf("invalid key: %s", key)
	}

	rows, err := s.db.QueryContext(ctx, spansQuery, value, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to query spans: %w", err)
	}
	defer rows.Close()

	spans, err = scanSpans(rows)
	if err != nil {
		return nil, nil, err
	}

	// Query logs using static queries per key (avoids gosec G201)
	var logsQuery string
	switch key {
	case "trace_id":
		logsQuery = "SELECT * FROM logs WHERE trace_id = ? ORDER BY time_ns LIMIT ?"
	case "run_id":
		logsQuery = "SELECT * FROM logs WHERE run_id = ? ORDER BY time_ns LIMIT ?"
	case "job_id":
		logsQuery = "SELECT * FROM logs WHERE job_id = ? ORDER BY time_ns LIMIT ?"
	}

	rows, err = s.db.QueryContext(ctx, logsQuery, value, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to query logs: %w", err)
	}
	defer rows.Close()

	logs, err = scanLogs(rows)
	if err != nil {
		return nil, nil, err
	}

	return spans, logs, nil
}

// maxTraceSpans caps the number of spans GetTrace returns, bounding memory for
// a single (possibly unauthenticated-reachable) trace lookup.
const maxTraceSpans = 10000

// GetTrace retrieves the spans for a given trace ID, ordered by start time and
// capped at maxTraceSpans to prevent an unbounded result set from exhausting
// memory.
func (s *Store) GetTrace(
	ctx context.Context,
	traceID string,
) (spans []map[string]any, err error) {
	query := "SELECT * FROM spans WHERE trace_id = ? ORDER BY start_ns LIMIT ?"
	rows, err := s.db.QueryContext(ctx, query, traceID, maxTraceSpans)
	if err != nil {
		return nil, fmt.Errorf("failed to query trace: %w", err)
	}
	defer rows.Close()

	return scanSpans(rows)
}

// QueryMetrics retrieves metrics by name, ordered by time_ns.
func (s *Store) QueryMetrics(
	ctx context.Context,
	name string,
	limit int,
) (metrics []map[string]any, err error) {
	if limit <= 0 {
		limit = 1000
	}
	if limit > 10000 {
		limit = 10000
	}

	query := "SELECT * FROM metrics WHERE name = ? ORDER BY time_ns LIMIT ?"
	rows, err := s.db.QueryContext(ctx, query, name, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query metrics: %w", err)
	}
	defer rows.Close()

	return scanMetrics(rows)
}

// QueryLogs retrieves log/event records, optionally filtered by event.name and a
// minimum severity number, ordered by time. Both filters are optional: an empty
// eventName matches all events; a minSeverity of 0 applies no severity floor.
// (OTLP severity numbers: 1-4 trace, 5-8 debug, 9-12 info, 13-16 warn,
// 17-20 error, 21-24 fatal.)
func (s *Store) QueryLogs(
	ctx context.Context,
	eventName string,
	minSeverity int,
	limit int,
) (logs []map[string]any, err error) {
	if limit <= 0 {
		limit = 1000
	}
	if limit > 10000 {
		limit = 10000
	}

	// Assemble the WHERE clause from fixed fragments only — values are always
	// bound as parameters, so no identifier is ever interpolated (gosec G201).
	where := ""
	args := []any{}
	if eventName != "" {
		where += " AND event_name = ?"
		args = append(args, eventName)
	}
	if minSeverity > 0 {
		where += " AND severity_number >= ?"
		args = append(args, minSeverity)
	}
	args = append(args, limit)

	query := "SELECT * FROM logs WHERE 1=1" + where + " ORDER BY time_ns LIMIT ?"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query logs: %w", err)
	}
	defer rows.Close()

	return scanLogs(rows)
}

// scanSpans scans rows from a spans query into maps.
func scanSpans(rows *sql.Rows) ([]map[string]any, error) {
	results := make([]map[string]any, 0)

	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get columns: %w", err)
	}

	for rows.Next() {
		values := make([]any, len(cols))
		valuePtrs := make([]any, len(cols))
		for i := range cols {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		entry := make(map[string]any)
		for i, col := range cols {
			var v any
			val := values[i]
			b, ok := val.([]byte)
			if ok {
				v = string(b)
			} else {
				v = val
			}
			entry[col] = v
		}

		// Decode JSON attributes and events
		if attrsStr, ok := entry["attributes"].(string); ok && attrsStr != "" {
			var attrs map[string]any
			if err := json.Unmarshal([]byte(attrsStr), &attrs); err == nil {
				entry["attributes"] = attrs
			}
		}

		if eventsStr, ok := entry["events"].(string); ok && eventsStr != "" {
			var events []map[string]any
			if err := json.Unmarshal([]byte(eventsStr), &events); err == nil {
				entry["events"] = events
			}
		}

		results = append(results, entry)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	return results, nil
}

// scanLogs scans rows from a logs query into maps.
func scanLogs(rows *sql.Rows) ([]map[string]any, error) {
	results := make([]map[string]any, 0)

	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get columns: %w", err)
	}

	for rows.Next() {
		values := make([]any, len(cols))
		valuePtrs := make([]any, len(cols))
		for i := range cols {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		entry := make(map[string]any)
		for i, col := range cols {
			var v any
			val := values[i]
			b, ok := val.([]byte)
			if ok {
				v = string(b)
			} else {
				v = val
			}
			entry[col] = v
		}

		// Decode JSON attributes
		if attrsStr, ok := entry["attributes"].(string); ok && attrsStr != "" {
			var attrs map[string]any
			if err := json.Unmarshal([]byte(attrsStr), &attrs); err == nil {
				entry["attributes"] = attrs
			}
		}

		results = append(results, entry)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	return results, nil
}

// scanMetrics scans rows from a metrics query into maps.
func scanMetrics(rows *sql.Rows) ([]map[string]any, error) {
	results := make([]map[string]any, 0)

	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get columns: %w", err)
	}

	for rows.Next() {
		values := make([]any, len(cols))
		valuePtrs := make([]any, len(cols))
		for i := range cols {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		entry := make(map[string]any)
		for i, col := range cols {
			var v any
			val := values[i]
			b, ok := val.([]byte)
			if ok {
				v = string(b)
			} else {
				v = val
			}
			entry[col] = v
		}

		// Decode JSON attributes
		if attrsStr, ok := entry["attributes"].(string); ok && attrsStr != "" {
			var attrs map[string]any
			if err := json.Unmarshal([]byte(attrsStr), &attrs); err == nil {
				entry["attributes"] = attrs
			}
		}

		results = append(results, entry)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	return results, nil
}

// ErrorSpans filters spans with error status (status_code == 2).
func ErrorSpans(spans []map[string]any) []map[string]any {
	errors := make([]map[string]any, 0)
	for _, span := range spans {
		if statusCode, ok := span["status_code"]; ok {
			if code, ok := statusCode.(int64); ok && code == 2 {
				errors = append(errors, span)
			}
		}
	}
	return errors
}

// DeleteBefore deletes all spans, logs, and metrics before cutoffNs.
func (s *Store) DeleteBefore(ctx context.Context, cutoffNs int64) (int64, error) {
	var totalDeleted int64

	// Delete spans
	result, err := s.db.ExecContext(ctx, "DELETE FROM spans WHERE start_ns < ?", cutoffNs)
	if err != nil {
		return 0, fmt.Errorf("failed to delete spans: %w", err)
	}
	spansDeleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get rows affected for spans: %w", err)
	}
	totalDeleted += spansDeleted

	// Delete logs
	result, err = s.db.ExecContext(ctx, "DELETE FROM logs WHERE time_ns < ?", cutoffNs)
	if err != nil {
		return 0, fmt.Errorf("failed to delete logs: %w", err)
	}
	logsDeleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get rows affected for logs: %w", err)
	}
	totalDeleted += logsDeleted

	// Delete metrics
	result, err = s.db.ExecContext(ctx, "DELETE FROM metrics WHERE time_ns < ?", cutoffNs)
	if err != nil {
		return 0, fmt.Errorf("failed to delete metrics: %w", err)
	}
	metricsDeleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get rows affected for metrics: %w", err)
	}
	totalDeleted += metricsDeleted

	if totalDeleted > 0 {
		s.reclaim(ctx)
	}
	return totalDeleted, nil
}

// reclaim returns the space a retention DELETE freed to the filesystem.
//
// incremental_vacuum moves pages off the freelist and truncates the database
// (on files created with auto_vacuum=INCREMENTAL, which is every file Open
// creates; on older files and :memory: it is a no-op and freed pages are reused
// in place). In WAL mode both the DELETE and the vacuum are written to the -wal
// file first, which SQLite never shrinks on its own — without the TRUNCATE
// checkpoint the WAL kept roughly the bytes just reclaimed, so total disk use
// went up, not down. Best-effort: retention already deleted the rows, so a
// failure here (e.g. a long-lived reader blocking the checkpoint) is not fatal
// and the next pass retries.
func (s *Store) reclaim(ctx context.Context) {
	_, _ = s.db.ExecContext(ctx, "PRAGMA incremental_vacuum")
	s.truncateWAL(ctx)
}

// truncateWAL checkpoints and truncates the WAL without ever waiting.
//
// A TRUNCATE checkpoint takes the writer lock and then waits, through the busy
// handler, for every open reader to finish. With the pool's 5 s busy_timeout,
// one long reader (a DuckDB READ_ONLY attach mid-query) stalled all ingest for
// 5 s on every retention pass, and batches queued behind it could time out.
// Running it on a connection with busy_timeout=0 makes it opportunistic: it
// checkpoints what it can and gives up immediately if a reader or writer is in
// the way; the next pass tries again.
func (s *Store) truncateWAL(ctx context.Context) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		return
	}
	_, _ = conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
		// Never hand a connection without its busy timeout back to the pool.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}

// Ping verifies the database connection is alive (used for readiness checks).
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// DBSize returns the bytes the database is actually using:
// (page_count - freelist_count) * page_size.
//
// page_count alone is the file's high-water mark: a DELETE moves pages to the
// freelist without shrinking it, so a size check on page_count never sees
// eviction make progress — EnforceMaxSize used to keep deleting until every
// table was empty. Free pages are reused by later inserts (or truncated away
// by reclaim), so the in-use figure is the one retention can steer by.
func (s *Store) DBSize(ctx context.Context) (int64, error) {
	var pageCount, freePages, pageSize int64
	if err := s.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return 0, fmt.Errorf("failed to read page_count: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freePages); err != nil {
		return 0, fmt.Errorf("failed to read freelist_count: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("failed to read page_size: %w", err)
	}
	return (pageCount - freePages) * pageSize, nil
}

// EnforceMaxSize evicts the oldest rows (FIFO by timestamp) across spans, logs,
// and metrics until the database's in-use size (DBSize) is under maxBytes, or
// until nothing is left to delete. Returns the number of rows deleted.
// maxBytes <= 0 disables the guard.
func (s *Store) EnforceMaxSize(ctx context.Context, maxBytes int64) (int64, error) {
	if maxBytes <= 0 {
		return 0, nil
	}

	const batch = 1000 // rows per table per pass — bounded work per iteration
	var totalDeleted int64
	defer func() {
		if totalDeleted > 0 {
			s.reclaim(ctx)
		}
	}()

	for {
		size, err := s.DBSize(ctx)
		if err != nil {
			return totalDeleted, err
		}
		if size <= maxBytes {
			return totalDeleted, nil
		}

		// Delete the oldest batch from each table. Static queries — no
		// identifier interpolation (gosec G201).
		deletes := []struct{ table, tsCol string }{
			{"spans", "start_ns"},
			{"logs", "time_ns"},
			{"metrics", "time_ns"},
		}
		var passDeleted int64
		for _, d := range deletes {
			var q string
			switch d.table {
			case "spans":
				q = "DELETE FROM spans WHERE rowid IN (SELECT rowid FROM spans ORDER BY start_ns LIMIT ?)"
			case "logs":
				q = "DELETE FROM logs WHERE rowid IN (SELECT rowid FROM logs ORDER BY time_ns LIMIT ?)"
			case "metrics":
				q = "DELETE FROM metrics WHERE rowid IN (SELECT rowid FROM metrics ORDER BY time_ns LIMIT ?)"
			}
			res, err := s.db.ExecContext(ctx, q, batch)
			if err != nil {
				return totalDeleted, fmt.Errorf("failed to evict from %s: %w", d.table, err)
			}
			n, _ := res.RowsAffected()
			passDeleted += n
		}
		totalDeleted += passDeleted

		// Nothing left to delete but still over cap — checkpoint to reclaim WAL
		// pages, then stop to avoid an infinite loop.
		if passDeleted == 0 {
			s.truncateWAL(ctx)
			return totalDeleted, nil
		}
	}
}

// Close closes the database connection.
func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}
