package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// filepath.Clean strips a leading "./" on Unix, so these pass a raw-input
// check but would reach the driver as a URI / the in-memory sentinel.
func TestValidateDBPathChecksCleanedPath(t *testing.T) {
	// Invariant on every OS: either rejected, or what reaches the driver is
	// neither a URI nor the in-memory sentinel. (On Unix these are rejected;
	// on Windows Clean keeps a ".\" prefix in front of a colon, so they are
	// plain relative paths.)
	for _, p := range []string{"./file::memory:", "./FILE:x.db", "a/../file:x.db", "./:memory:"} {
		got, err := validateDBPath(p)
		if errors.Is(err, ErrDBPathURI) {
			continue
		}
		if err != nil {
			t.Errorf("validateDBPath(%q): unexpected error %v", p, err)
			continue
		}
		if strings.HasPrefix(strings.ToLower(got), "file:") || got == MemoryPath {
			t.Errorf("validateDBPath(%q) = %q: the driver would reinterpret it", p, got)
		}
	}
	if got, err := validateDBPath("./dir/../telemetry.db"); err != nil || got != "telemetry.db" {
		t.Errorf("plain relative path: got (%q, %v)", got, err)
	}
}

// A fresh pooled connection must not need the write lock just to open:
// setting auto_vacuum per connection used to compile to a write transaction,
// so read-only queries on new connections queued behind writers and failed
// with SQLITE_BUSY after the 5 s busy timeout.
func TestNewConnectionDoesNotWaitOnWriter(t *testing.T) {
	ctx := context.Background()
	st, _ := fileStore(t)

	writer, err := st.db.Conn(ctx)
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer writer.Close()
	if _, err := writer.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	defer func() { _, _ = writer.ExecContext(ctx, "ROLLBACK") }()

	start := time.Now()
	reader, err := st.db.Conn(ctx) // writer is checked out, so this is a new connection
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer reader.Close()
	var n int
	if err := reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM spans").Scan(&n); err != nil {
		t.Fatalf("read on fresh connection while a writer holds the lock: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("read on a fresh connection took %v behind a writer, want immediate", d)
	}
}

// An external reader holding a snapshot (a DuckDB READ_ONLY attach mid-query)
// must not stall retention or ingest. The TRUNCATE checkpoint used to wait the
// full busy timeout for that reader while holding the writer lock.
func TestRetentionDoesNotWaitOnReaders(t *testing.T) {
	ctx := context.Background()
	st, path := fileStore(t)
	insertBulkSpans(t, st, 2000)

	ext, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer ext.Close()
	tx, err := ext.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM spans").Scan(&n); err != nil {
		t.Fatalf("reader select: %v", err)
	}

	start := time.Now()
	if _, err := st.DeleteBefore(ctx, 1000); err != nil {
		t.Fatalf("DeleteBefore with an open reader: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("DeleteBefore took %v with an open reader, want no busy-wait", d)
	}
	start = time.Now()
	insertBulkSpans(t, st, 10)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("ingest after retention took %v with an open reader", d)
	}
}

// dsnFor appends a query string to the operator's path, so characters that
// mean something in a URL or query string must still reach the filesystem
// verbatim: the database must land at exactly the path given.
func TestOpenOddPathCharacters(t *testing.T) {
	for _, name := range []string{"with space.db", "hash#frag.db", "amp&x=1.db", "pct%20.db", "unicodé.db"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			st, err := Open(path)
			if err != nil {
				t.Fatalf("Open(%q): %v", path, err)
			}
			defer st.Close()
			if err := st.InitSchema(context.Background()); err != nil {
				t.Fatalf("InitSchema: %v", err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("database not created at the exact path %q: %v", path, err)
			}
			var busy int
			if err := st.db.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil || busy != 5000 {
				t.Errorf("busy_timeout = %d (%v), want 5000", busy, err)
			}
		})
	}
}
