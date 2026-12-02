# Contributing to otelstore

Thanks for your interest. otelstore is a small, single-binary local OpenTelemetry
backend; contributions that keep it small, dependency-free, and easy to run are
very welcome.

## Ground rules

- **Stay single-binary and pure-Go.** No CGO. `CGO_ENABLED=0 go build ./...`
  must succeed — that is what lets otelstore ship as one static executable on
  macOS, Linux, and Windows. Don't add a dependency that pulls in a C toolchain.
- **Keep the store generic.** Only the flat correlation keys `run_id` and
  `job_id` are promoted to columns; everything else (including OpenTelemetry
  `gen_ai.*` attributes) is stored as generic JSON. Don't special-case attribute
  names in the store.
- **Small surface.** No UI, no metrics dashboards, no extra query languages.
  otelstore ingests OTLP and answers fixed queries; richer views belong in
  tools you point at it (e.g. Grafana).

## Development

```sh
# build and run the full gate before opening a PR
gofmt -l .           # must list nothing; `gofmt -w .` fixes it
CGO_ENABLED=0 go build ./...
go vet ./...
go test ./...
```

If you have them installed, please also run the security/quality tools this
project gates on:

```sh
gosec ./...          # must be 0 issues
staticcheck ./...
govulncheck ./...
```

The repo is a single Go module (`github.com/3rg0n/otelstore`, no `go.work`), so
`go install github.com/3rg0n/otelstore/cmd/otelstore@latest` works. The
`emit/` package in it is the Go helper library for producing conformant OTLP
spans; `emit/rust` is the Rust equivalent, a separate Cargo crate tested with
`cargo test` from that directory (see `docs/overlay-schema.md`).

End-to-end tests build the binary and drive it over real sockets. They are
behind a build tag, so `go test ./...` skips them:

```sh
go test -tags e2e ./test/e2e/ -v
```

### Dependencies

Keep the module, the Rust crate and the CI tool pins current. Dependabot opens
the routine bumps; to bump by hand:

```sh
go get -u ./... && go mod tidy       # then re-run the full gate above
(cd emit/rust && cargo update && cargo test)
```

`go get -u` can leave sibling modules of one project on different versions
(e.g. `go.opentelemetry.io/otel` vs `otel/sdk`); check `go.mod` and pin
siblings to the same release. A new dependency must still build with
`CGO_ENABLED=0`.

**`modernc.org/libc` and `modernc.org/memory` must match what
`modernc.org/sqlite` pins**, exactly. The SQLite engine is C transpiled against
one libc release, and upstream doesn't support mixing them
([cznic/sqlite#177](https://gitlab.com/cznic/sqlite/-/issues/177)). `go get -u`
raises them past that pin, so after bumping sqlite:

```sh
grep -E 'modernc.org/(libc|memory) ' "$(go list -m -f '{{.Dir}}' modernc.org/sqlite)/go.mod"
go get modernc.org/libc@<that version> modernc.org/memory@<that version> && go mod tidy
```

Dependabot ignores `libc` and `memory` for this reason; they move only with a
`sqlite` bump.

### Store changes

The store is SQLite (`modernc.org/sqlite`). Two things are easy to get wrong:

- **Every query must be served by an index, in the order it sorts.**
  `internal/store/retention_test.go` runs `EXPLAIN QUERY PLAN` over the hot read
  paths and both retention paths and fails on a full scan or a temp B-tree sort.
  A new query, or a changed one, belongs in that test (its SQL mirrors the
  literals in `store.go`).
- **Connection settings go in `connPragmas`, never `db.Exec`.** Pragmas such as
  `busy_timeout` are per-connection; an `Exec` reaches one pooled connection and
  leaves the rest at their defaults. Only cheap, read-only-safe settings belong
  there: one that writes (like `auto_vacuum`) would make every new connection
  wait for the write lock, so it goes in `bootstrapPragmas` instead.
- **Size is in-use pages, not file size.** `DBSize` is
  `(page_count - freelist_count) * page_size`; `page_count` alone never drops
  after a `DELETE`, and a size check built on it evicts everything.

Schema changes must work on an existing database file: use `IF NOT EXISTS` /
`IF EXISTS`, and drop indexes a new one supersedes in `InitSchema`.

## Pull requests

- Keep each PR focused on one change; include tests with real assertions.
- Update `CHANGELOG.md` under `[Unreleased]`.
- For decisions that are costly to reverse (storage engine, public API shape,
  security posture), add or reference an ADR in `docs/adr/`.
- Describe how you verified the change — ideally against the running binary, not
  just unit tests.

## Reporting issues

Open an issue with: what you ran (command + flags), what you expected, what
happened, and your OS/arch. For ingest problems, note the OTLP protocol
(`grpc` vs `http/protobuf`) and endpoint you used.

## License

By contributing, you agree that your contributions are licensed under the
project's [MIT License](LICENSE).
