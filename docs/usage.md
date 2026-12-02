# Usage

Deeper reference for pointing OTLP sources at otelstore and querying it back.
For the overview, see the top-level [README](../README.md).

## OTLP endpoint matrix

otelstore accepts OTLP over two transports simultaneously. Which one a client
uses depends on `OTEL_EXPORTER_OTLP_PROTOCOL`.

| Protocol           | Address                  | Notes                                        |
|--------------------|--------------------------|----------------------------------------------|
| `grpc`             | `http://localhost:4317`  | Bare host:port, no path. OTel default.       |
| `http/protobuf`    | `http://localhost:4318`  | Paths appended automatically (see below).    |
| `http/json`        | `http://localhost:4318`  | Same port and paths. SDK support is optional — see below. |

Both HTTP encodings are served on `:4318` at the same paths, as the OTLP spec
prescribes. The encoding is chosen per request from `Content-Type`:
`application/json` is decoded as JSON-encoded protobuf, anything else (including
an absent header) as binary protobuf. Responses — including `4xx`/`5xx`, whose
bodies are a `google.rpc.Status` — use the same `Content-Type` as the request.

Note that `http/json` is a spec-defined value for
`OTEL_EXPORTER_OTLP_PROTOCOL`, but SDKs are only required to support `grpc` and
`http/protobuf` and *may* support `http/json`. So whether you can select it via
that variable depends on your SDK; otelstore accepts it either way, since it
keys off `Content-Type` rather than the client's protocol setting.

HTTP ingest paths (`http/protobuf` and `http/json` alike):

| Signal  | Path          |
|---------|---------------|
| Traces  | `/v1/traces`  |
| Logs    | `/v1/logs`    |
| Metrics | `/v1/metrics` |

## Pointing a generic OTLP source at otelstore

Standard OpenTelemetry SDK environment variables apply:

```sh
# gRPC (default)
export OTEL_EXPORTER_OTLP_PROTOCOL=grpc
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317

# or HTTP — protobuf or JSON, same port (http/json only if your SDK supports it)
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318

# auth, if otelstore was started with -auth-token
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer <token>"
```

Per-signal overrides (`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `..._LOGS_...`,
`..._METRICS_...`) work as usual and can point different signals here.

## Correlation keys

otelstore promotes two flat attributes to indexed columns for fast lookup:
`run_id` and `job_id`. Anything else — including OpenTelemetry GenAI
(`gen_ai.*`) attributes — is stored generically as JSON and returned in the
`attributes` object. Emit `run_id`/`job_id` on your spans/logs/metrics to make
the correlated query (`/v1/query?job_id=...`) most useful. See
`docs/overlay-schema.md` for the emit-side contract and the `emit/` helper
libraries.

## Query API

### `GET /v1/query`

Correlated spans + logs for exactly one key. Supplying zero or more than one of
the three filters returns `400`.

| Param      | Meaning                          |
|------------|----------------------------------|
| `job_id`   | single task                      |
| `run_id`   | whole run                        |
| `trace_id` | one trace                        |
| `limit`    | max rows (default 1000, max 10000) |

Response: `{ "spans": [...], "logs": [...] }`.

### `GET /v1/traces/{trace_id}`

All spans for a trace, ordered by start time:
`{ "trace_id": "...", "spans": [...] }`.

### `GET /v1/metrics?name=<name>`

Metric data points by name, ordered by time:
`{ "metrics": [ { "name", "value_double", "time_ns", "run_id", "job_id", "attributes" } ] }`.

### `GET /v1/logs?event_name=<name>&min_severity=<n>`

Log/event records, ordered by time. OTLP events are log records carrying an
`event.name`, which otelstore promotes to a queryable field. Both params are
optional — no `event_name` matches all events; `min_severity` of 0 applies no
floor. Severity numbers: 1-4 trace, 5-8 debug, 9-12 info, 13-16 warn,
17-20 error, 21-24 fatal. Response: `{ "logs": [...] }`.

### `GET /healthz`, `GET /readyz`

Liveness and readiness probes. `/readyz` returns 503 if the store is
unreachable. Both always bypass auth so external health-checkers can probe
without a token.

## MCP tools (`:4320`)

otelstore exposes the query surface as Model Context Protocol tools over
streamable HTTP, so an agent can inspect its own telemetry:

| Tool         | Input       | Returns                                  |
|--------------|-------------|------------------------------------------|
| `query_job`  | `job_id`    | spans, logs, and an `errors` array       |
| `query_run`  | `run_id`    | spans, logs                              |
| `get_trace`  | `trace_id`  | spans                                    |

`query_job` surfaces error-status spans in a dedicated `errors` array so a
failing agent gets its failure context in one call.

## Retention

By default otelstore keeps everything. Two independent FIFO limits bound the
store, and they can be combined:

- **Age** — `-retention <duration>` deletes spans, logs, and metrics older than
  the window (e.g. `-retention 4320h` keeps 180 days).
- **Size** — `-max-size <bytes>` evicts the oldest rows once the data in the
  database exceeds the cap, until it's back under. Size means pages in use, not
  the raw file length: the WAL file (`telemetry.db-wal`) is not counted, and it
  is normally a few MB.

A single background sweeper applies whichever limits are set. Suitable for a
long-running local daemon so the SQLite file stays bounded.

Database files created by this version shrink after retention deletes rows
(SQLite incremental auto-vacuum). A file created by an older version keeps its
size but reuses the freed space, so it stops growing. To convert it so it can
shrink, stop otelstore and run `VACUUM` once with any SQLite client, after
`PRAGMA auto_vacuum = INCREMENTAL;`.

## Redacting sensitive attributes

Attributes are stored verbatim as JSON, and telemetry legitimately carries
secrets and PII in them — `Authorization` headers, prompts, user identifiers. The
database file usually outlives the incident it was opened for, so
`-redact-attrs` (or `OTELSTORE_REDACT_ATTRS`) replaces chosen values with
`[REDACTED]` at ingest, before anything is written:

```sh
otelstore -db-path ./telemetry.db   -redact-attrs "authorization,api.key,gen_ai.prompt*"
```

- A rule is either an **exact key** (`authorization`) or a **prefix glob** ending
  in `*` (`gen_ai.prompt*`, matching `gen_ai.prompt.0.content` and anything else
  under that prefix). Matching is case-insensitive. A bare `*` redacts every
  attribute.
- The **key is kept**; only the value is replaced. A reader can tell an attribute
  was present and withheld from one that was never emitted.
- Redaction is **at ingest**, not at query time — the value never reaches the
  SQLite file, so it cannot be recovered from a backup or by reading the DB
  directly.
- It applies to **all three signals** (spans, logs, metric data points), to
  attributes merged in from resource and scope rather than only record-level
  ones, and to **span event** attributes.
- It is **opt-in with no default list.** otelstore's store never interprets
  attribute names — that genericness is deliberate (see `CONTRIBUTING.md`) — so
  which keys are sensitive is a decision only you can make. With no rules set,
  nothing is altered.
- Redacting `run_id` or `job_id` also redacts the **indexed column**, not just
  the JSON, which is usually what you want if the correlation key itself names a
  tenant. It does mean those records are no longer queryable by that key.

The startup log states what is being redacted, e.g.
`Attribute redaction enabled for 3 key rule(s): authorization, api.key,
gen_ai.prompt*`.

Redaction only covers attribute *values*. A secret pasted into a span name, a log
body, or an event name is still stored — keep those out at the emitter.

## Ad-hoc analytics with DuckDB

otelstore answers fixed queries; it has no query language of its own and won't
embed one (DuckDB needs CGO, which would end the single static binary). For
aggregations, ad-hoc SQL, or Parquet export, point [DuckDB](https://duckdb.org)
at the database file with its `sqlite` extension. This works **while otelstore is
running**: DuckDB reads through SQLite's WAL, so it sees rows that haven't been
checkpointed yet.

```sql
-- duckdb   (the first ATTACH downloads the sqlite extension; needs network once)
ATTACH 'telemetry.db' AS otel (TYPE sqlite, READ_ONLY);

-- token usage by model
SELECT attributes->>'$."gen_ai.request.model"'                        AS model,
       count(*)                                                     AS calls,
       sum((attributes->>'$."gen_ai.usage.input_tokens"')::BIGINT)  AS input_tokens,
       sum((attributes->>'$."gen_ai.usage.output_tokens"')::BIGINT) AS output_tokens
FROM otel.spans
GROUP BY ALL
ORDER BY input_tokens DESC;

-- timestamps and durations (start_ns/end_ns are Unix nanoseconds)
SELECT run_id, job_id, name,
       make_timestamp_ns(start_ns)  AS started,
       (end_ns - start_ns) / 1e6    AS duration_ms
FROM otel.spans
ORDER BY start_ns DESC
LIMIT 20;

-- export to Parquet for Polars, pandas, Spark, Grafana's DuckDB datasource, ...
COPY (SELECT *, make_timestamp_ns(start_ns) AS start_ts FROM otel.spans)
  TO 'spans.parquet' (FORMAT parquet);
```

One-shot from a shell: `duckdb -c "ATTACH 'telemetry.db' AS otel (TYPE sqlite, READ_ONLY); SELECT count(*) FROM otel.spans;"`.

- **Always attach `READ_ONLY`.** A writable attach lets a DuckDB write
  transaction take SQLite's write lock; otelstore waits 5 s and then rejects the
  ingest batch (HTTP 500; the server logs `database is locked`), and the client
  may drop it. Read-only attaches never block ingest.
- **Quote attribute keys.** They contain dots, so the JSON path must quote them:
  `'$."gen_ai.request.model"'`. Unquoted, `'$.gen_ai.request.model'` returns
  `NULL` without an error.
- **New rows appear on the next query.** No re-attach is needed. Inside an
  explicit `BEGIN … COMMIT` DuckDB sees one snapshot. A long-open transaction
  also stops otelstore from truncating its WAL after retention, so keep them short.
- **The file has no bearer-token check.** `-auth-token` protects the network
  endpoints, not `telemetry.db`; whoever can read the file can read all stored
  telemetry, which is redacted only if `-redact-attrs` was set at ingest time.
  File-system permissions are the control.

Tested with DuckDB v2.0.1 against a live otelstore on Windows (forward- and
back-slash paths both work).

## Metrics support notes

Gauge and Sum metric types are ingested (each data point stored with its
double/int value). Histogram data points are currently skipped rather than
errored — a client sending histograms will not fail, but those points are not
stored yet.
