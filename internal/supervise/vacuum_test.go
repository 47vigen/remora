package supervise

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openTestSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open %s: %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func pragmaInt(ctx context.Context, t *testing.T, db *sql.DB, pragma string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&n); err != nil {
		t.Fatalf("PRAGMA %s: %v", pragma, err)
	}
	return n
}

func populateAndDelete(ctx context.Context, t *testing.T, db *sql.DB, rows int) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `CREATE TABLE items (id INTEGER PRIMARY KEY, body TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	payload := strings.Repeat("x", 1500)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO items (id, body) VALUES (?, ?)`)
	if err != nil {
		t.Fatalf("prepare insert: %v", err)
	}
	for i := 1; i <= rows; i++ {
		if _, err := stmt.ExecContext(ctx, i, fmt.Sprintf("%d-%s", i, payload)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit inserts: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM items WHERE id > 10`); err != nil {
		t.Fatalf("delete rows: %v", err)
	}
}

func TestIncrementalVacuumBounded(t *testing.T) {
	ctx := t.Context()

	t.Run("missing file is a no-op", func(t *testing.T) {
		freed, err := IncrementalVacuumStep(ctx, filepath.Join(t.TempDir(), "missing.db"), 10)
		if err != nil {
			t.Fatalf("missing file: err = %v, want nil", err)
		}
		if freed != 0 {
			t.Fatalf("missing file: freed = %d, want 0", freed)
		}
	})

	t.Run("non-incremental auto_vacuum is a no-op", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "none.db")
		db := openTestSQLite(t, dbPath)
		if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum = NONE`); err != nil {
			t.Fatal(err)
		}
		populateAndDelete(ctx, t, db, 120)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		freed, err := IncrementalVacuumStep(ctx, dbPath, 10)
		if err != nil {
			t.Fatalf("IncrementalVacuumStep: %v", err)
		}
		if freed != 0 {
			t.Fatalf("freed = %d, want 0 when auto_vacuum != 2", freed)
		}
	})

	t.Run("incremental vacuum respects page bound and 25% freelist threshold", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "logs.db")
		db := openTestSQLite(t, dbPath)
		if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
			t.Fatal(err)
		}
		populateAndDelete(ctx, t, db, 200)

		pageCount := pragmaInt(ctx, t, db, "page_count")
		freelistBefore := pragmaInt(ctx, t, db, "freelist_count")
		if freelistBefore*100 <= pageCount*25 {
			t.Fatalf("setup did not exceed 25%% freelist: freelist=%d page_count=%d", freelistBefore, pageCount)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		freed, err := IncrementalVacuumStep(ctx, dbPath, 10)
		if err != nil {
			t.Fatalf("IncrementalVacuumStep: %v", err)
		}
		if freed <= 0 || freed > 10 {
			t.Fatalf("freed = %d, want 1..10", freed)
		}

		checkDB := openTestSQLite(t, dbPath)
		freelistAfter := pragmaInt(ctx, t, checkDB, "freelist_count")
		if got := freelistBefore - freelistAfter; got != freed {
			t.Fatalf("freelist dropped by %d, IncrementalVacuumStep returned %d", got, freed)
		}

		// Drain remaining freelist below 25% threshold, then confirm IncrementalVacuumStep becomes a no-op.
		if _, err := checkDB.ExecContext(ctx, `PRAGMA incremental_vacuum`); err != nil {
			t.Fatal(err)
		}
		if got := pragmaInt(ctx, t, checkDB, "freelist_count"); got != 0 {
			t.Fatalf("freelist after full incremental_vacuum = %d, want 0", got)
		}
		if err := checkDB.Close(); err != nil {
			t.Fatal(err)
		}

		freed, err = IncrementalVacuumStep(ctx, dbPath, 10)
		if err != nil {
			t.Fatalf("second IncrementalVacuumStep: %v", err)
		}
		if freed != 0 {
			t.Fatalf("second IncrementalVacuumStep freed = %d, want 0 below threshold", freed)
		}
	})
}

func TestRunLogVacuum(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "logs.db")
	db := openTestSQLite(t, dbPath)
	if _, err := db.ExecContext(t.Context(), `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
		t.Fatal(err)
	}
	populateAndDelete(t.Context(), t, db, 120)
	freelistBefore := pragmaInt(t.Context(), t, db, "freelist_count")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunLogVacuum(ctx, dbPath, 10*time.Millisecond, slog.New(slog.DiscardHandler))
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		check := openTestSQLite(t, dbPath)
		freelistNow := pragmaInt(t.Context(), t, check, "freelist_count")
		_ = check.Close()
		if freelistNow < freelistBefore {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunLogVacuum did not stop after cancel")
	}

	check := openTestSQLite(t, dbPath)
	freelistAfter := pragmaInt(t.Context(), t, check, "freelist_count")
	if freelistAfter >= freelistBefore {
		t.Fatalf("RunLogVacuum did not shrink freelist: before=%d after=%d", freelistBefore, freelistAfter)
	}
}
