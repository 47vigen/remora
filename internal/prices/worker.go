package prices

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/47vigen/remora/internal/store"
)

// DefaultInterval is the default refresh cadence when Worker.Interval is unset.
const DefaultInterval = 24 * time.Hour

// Store reads and replaces the persisted price catalogue. *store.Store implements it.
type Store interface {
	Catalog(ctx context.Context) ([]store.CatalogEntry, time.Time, error)
	ReplaceCatalog(ctx context.Context, entries []store.CatalogEntry, fetchedAt time.Time) error
}

// Worker keeps an in-memory *Catalog backed by the store and refreshes it periodically from URL.
// An empty URL disables fetching and serves the stored copy only.
type Worker struct {
	URL      string
	Interval time.Duration
	Store    Store
	Client   *http.Client
	Log      *slog.Logger

	catalog atomic.Pointer[Catalog]
	now     func() time.Time
}

// Current returns the active price catalogue. It never returns nil.
func (w *Worker) Current() *Catalog {
	if c := w.catalog.Load(); c != nil {
		return c
	}
	return NewCatalog(nil)
}

// Load builds the index from Store.Catalog and fetches once if the stored copy is empty or older than Interval.
// A failed fetch logs a warning and keeps the stored copy.
func (w *Worker) Load(ctx context.Context) error {
	if w.Store == nil {
		return errors.New("prices: store is required")
	}
	entries, fetchedAt, err := w.Store.Catalog(ctx)
	if err != nil {
		return fmt.Errorf("prices: load stored catalog: %w", err)
	}
	w.catalog.Store(NewCatalog(entries))

	if w.URL == "" {
		return nil
	}
	if len(entries) > 0 && !fetchedAt.IsZero() && w.clock().Sub(fetchedAt) < w.interval() {
		return nil
	}
	w.refresh(ctx)
	return nil
}

// Run fetches the catalogue every Interval until ctx is cancelled. When URL is empty, Run returns immediately.
func (w *Worker) Run(ctx context.Context) {
	if w.URL == "" {
		return
	}
	t := time.NewTicker(w.interval())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.refresh(ctx)
		}
	}
}

func (w *Worker) refresh(ctx context.Context) {
	entries, err := Fetch(ctx, w.Client, w.URL)
	if err != nil {
		w.logger().Warn("prices: fetch catalog failed; keeping stored copy", "err", err)
		return
	}
	if err := w.Store.ReplaceCatalog(ctx, entries, w.clock()); err != nil {
		w.logger().Warn("prices: store catalog failed; keeping stored copy", "err", err)
		return
	}
	w.catalog.Store(NewCatalog(entries))
}

func (w *Worker) interval() time.Duration {
	if w.Interval <= 0 {
		return DefaultInterval
	}
	return w.Interval
}

func (w *Worker) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now().UTC()
}

func (w *Worker) logger() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.New(slog.DiscardHandler)
}
