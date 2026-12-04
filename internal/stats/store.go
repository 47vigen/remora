// Package stats stores derived request statistics in minute buckets.
package stats

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	_ "modernc.org/sqlite" // registers the SQLite driver
)

const (
	schemaVersion = 3
	replayWindow  = 15 * time.Minute
)

const schema = `
CREATE TABLE minute (
    bucket_unix_min INTEGER NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    vk_id TEXT NOT NULL,
    rule_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    fallback INTEGER NOT NULL,
    requests INTEGER NOT NULL,
    errors INTEGER NOT NULL,
    cancelled INTEGER NOT NULL,
    prompt_tokens INTEGER NOT NULL,
    completion_tokens INTEGER NOT NULL,
    total_tokens INTEGER NOT NULL,
    cache_read_tokens INTEGER NOT NULL,
    cache_write_tokens INTEGER NOT NULL,
    actual_usd REAL NOT NULL,
    equivalent_usd REAL NOT NULL,
    saving_usd REAL NOT NULL,
    unpriced_actual INTEGER NOT NULL,
    unpriced_equivalent INTEGER NOT NULL,
    lat BLOB NOT NULL,
    PRIMARY KEY (bucket_unix_min, provider, model, vk_id, rule_id, key_id, fallback)
) WITHOUT ROWID;
CREATE TABLE seen (id TEXT PRIMARY KEY, ts INTEGER NOT NULL) WITHOUT ROWID;
CREATE INDEX seen_ts ON seen(ts);
CREATE TABLE unpriced_cost (
    id TEXT PRIMARY KEY,
    ts INTEGER NOT NULL,
    bucket_unix_min INTEGER NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    vk_id TEXT NOT NULL,
    rule_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    fallback INTEGER NOT NULL,
    equivalent_usd REAL NULL
) WITHOUT ROWID;
CREATE INDEX unpriced_cost_ts ON unpriced_cost(ts);
CREATE TABLE pending_settle (
    id TEXT PRIMARY KEY,
    actual_usd REAL NOT NULL,
    ts INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX pending_settle_ts ON pending_settle(ts);
CREATE TABLE cursor (name TEXT PRIMARY KEY, ts TEXT NOT NULL, id TEXT NOT NULL) WITHOUT ROWID;`

// Store holds the derived rollup, with a single SQLite connection serializing writes.
type Store struct {
	db           *sql.DB
	covMu        sync.RWMutex
	ready        bool
	coveredFrom  time.Time
	coveredTo    time.Time
	activeModels []string
}

// Coverage returns the time range [from, through] over which the request log feed has
// complete terminal-row coverage in this store, plus OAuth models currently in flight or
// recently completed on the tail. It returns ok=false until startup backfill completes or
// if the live tail feed drops events.
func (s *Store) Coverage() (from, through time.Time, active []string, ok bool) {
	s.covMu.RLock()
	defer s.covMu.RUnlock()
	if !s.ready {
		return time.Time{}, time.Time{}, nil, false
	}
	return s.coveredFrom, s.coveredTo, slices.Clone(s.activeModels), true
}

func (s *Store) setCoverage(from, through time.Time, active []string) {
	s.covMu.Lock()
	defer s.covMu.Unlock()
	if from.After(s.coveredFrom) {
		s.coveredFrom = from
	}
	if through.After(s.coveredTo) {
		s.coveredTo = through
	}
	s.activeModels = slices.Clone(active)
	s.ready = true
}

func (s *Store) invalidateCoverage() {
	s.covMu.Lock()
	defer s.covMu.Unlock()
	s.ready = false
	s.activeModels = nil
}

// Open opens the dedicated stats database at path. An existing database with a
// different schema version is discarded, so only one Store may own this path.
func Open(ctx context.Context, path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	s, err := open(ctx, abs)
	if err != nil {
		return nil, fmt.Errorf("open request stats: %w", err)
	}
	return s, nil
}

func open(ctx context.Context, path string) (*Store, error) {
	_, err := os.Stat(path)
	fresh := errors.Is(err, os.ErrNotExist)
	if err != nil && !fresh {
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=temp_store(MEMORY)&_txlock=immediate"}).String()
	connect := func() (*sql.DB, error) {
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		return db, nil
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	if !fresh {
		var version int
		if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			_ = db.Close()
			return nil, err
		}
		if version == schemaVersion {
			return &Store{db: db}, nil
		}
		if err := db.Close(); err != nil {
			return nil, err
		}
		for _, suffix := range []string{"-shm", "-wal", ""} {
			if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		db, err = connect()
		if err != nil {
			return nil, err
		}
	}
	s := &Store{db: db}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, fmt.Sprintf("%s\nPRAGMA user_version = %d", schema, schemaVersion))
		return err
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the SQLite connection.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Cursor is the last point committed by a log feed. The zero value means it has not started.
type Cursor struct {
	Timestamp time.Time
	ID        string
}

// Cursor returns the named feed's persisted position, or the zero value if absent.
func (s *Store) Cursor(ctx context.Context, name string) (Cursor, error) {
	var c Cursor
	var ts string
	err := s.db.QueryRowContext(ctx, `SELECT ts, id FROM cursor WHERE name = ?`, name).Scan(&ts, &c.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return Cursor{}, nil
	}
	if err != nil {
		return Cursor{}, err
	}
	c.Timestamp, err = time.Parse(time.RFC3339Nano, ts)
	return c, err
}

func (s *Store) setCursor(ctx context.Context, name string, pos Cursor) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO cursor (name, ts, id) VALUES (?, ?, ?)
ON CONFLICT(name) DO UPDATE SET ts = excluded.ts, id = excluded.id`, name, pos.Timestamp.UTC().Format(time.RFC3339Nano), pos.ID)
		return err
	})
}

func (s *Store) earliestMinute(ctx context.Context) (time.Time, bool, error) {
	var m sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(bucket_unix_min) FROM minute`).Scan(&m); err != nil {
		return time.Time{}, false, err
	}
	if !m.Valid {
		return time.Time{}, false, nil
	}
	return time.Unix(m.Int64*60, 0).UTC(), true, nil
}

// Prune removes expired minute buckets and replay IDs. The feed calls it hourly
// with the raw log retention; stats keep at least eight days.
func (s *Store) Prune(ctx context.Context, now time.Time, rawRetentionDays int) error {
	return s.prune(ctx, now, rawRetentionDays, now.Add(-replayWindow))
}

func (s *Store) prune(ctx context.Context, now time.Time, rawRetentionDays int, seenBefore time.Time) error {
	cutoff := now.UTC().AddDate(0, 0, -max(8, rawRetentionDays+1))
	err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM minute WHERE bucket_unix_min < ?`, unixMinute(cutoff)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM unpriced_cost WHERE bucket_unix_min < ?`, unixMinute(cutoff)); err != nil {
			return err
		}
		// Use insertion time, not request time: historical pages can overlap too.
		if seenBefore.Before(cutoff) {
			seenBefore = cutoff
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_settle WHERE ts < ?`, seenBefore.Unix()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM seen WHERE ts < ?`, seenBefore.Unix()); err != nil {
			return err
		}
		var ts string
		if err := tx.QueryRowContext(ctx, `SELECT ts FROM cursor WHERE name = ?`, feedStartCursor).Scan(&ts); err == nil {
			if prev, err := time.Parse(time.RFC3339Nano, ts); err == nil && prev.Before(cutoff) {
				if _, err := tx.ExecContext(ctx, `UPDATE cursor SET ts = ? WHERE name = ?`, cutoff.Format(time.RFC3339Nano), feedStartCursor); err != nil {
					return err
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.covMu.Lock()
	if cutoff.After(s.coveredFrom) {
		s.coveredFrom = cutoff
	}
	s.covMu.Unlock()
	return nil
}
