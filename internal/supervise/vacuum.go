package supervise

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // registers the SQLite driver
)

const (
	defaultVacuumPages      = 2000
	vacuumBusyTimeoutMillis = 2000
	vacuumAutoModeIncr      = 2
	vacuumFreelistPct       = 25
)

// IncrementalVacuumStep opens dbPath briefly with a short busy_timeout and reclaims up to pages
// free pages when auto_vacuum is INCREMENTAL (2) and the freelist exceeds 25% of total pages.
// It returns (0, nil) if dbPath does not exist yet or does not qualify, and never runs full VACUUM.
func IncrementalVacuumStep(ctx context.Context, dbPath string, pages int) (int, error) {
	if dbPath == "" {
		return 0, nil
	}
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	if pages <= 0 {
		pages = defaultVacuumPages
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return 0, err
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     abs,
		RawQuery: fmt.Sprintf("_pragma=busy_timeout(%d)", vacuumBusyTimeoutMillis),
	}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	var autoVacuum, pageCount, freelistBefore int64
	if err := db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		return 0, fmt.Errorf("read auto_vacuum: %w", err)
	}
	if autoVacuum != vacuumAutoModeIncr {
		return 0, nil
	}
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return 0, fmt.Errorf("read page_count: %w", err)
	}
	if pageCount <= 0 {
		return 0, nil
	}
	if err := db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freelistBefore); err != nil {
		return 0, fmt.Errorf("read freelist_count: %w", err)
	}
	if freelistBefore*100 <= pageCount*vacuumFreelistPct {
		return 0, nil
	}
	// SQLite PRAGMA incremental_vacuum only accepts a literal integer, not a bound parameter.
	if _, err := db.ExecContext(ctx, "PRAGMA incremental_vacuum("+strconv.Itoa(pages)+")"); err != nil { //nolint:gosec // G202: pages is a validated positive integer.
		return 0, fmt.Errorf("incremental vacuum: %w", err)
	}
	var freelistAfter int64
	if err := db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freelistAfter); err != nil {
		return 0, fmt.Errorf("read freelist_count after vacuum: %w", err)
	}
	return int(max(0, freelistBefore-freelistAfter)), nil
}

// RunLogVacuum runs bounded incremental vacuum checks on dbPath at each interval until ctx ends.
func RunLogVacuum(ctx context.Context, dbPath string, interval time.Duration, log *slog.Logger) {
	if interval <= 0 {
		interval = time.Hour
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			freed, err := IncrementalVacuumStep(ctx, dbPath, defaultVacuumPages)
			if err != nil {
				if ctx.Err() == nil {
					log.WarnContext(ctx, "request log vacuum failed", "err", err)
				}
				continue
			}
			if freed > 0 {
				log.InfoContext(ctx, "request log vacuumed", "freed_pages", freed)
			}
		}
	}
}
