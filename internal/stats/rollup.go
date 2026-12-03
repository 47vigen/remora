package stats

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/store"
)

// Row is one engine log row paired with its computed request cost.
type Row struct {
	bifrost.Log
	Cost store.RequestCost
}

// Dimensions are the untranslated request-log dimensions. Unset IDs are empty.
type Dimensions struct {
	Provider, Model                            string
	VirtualKeyID, RoutingRuleID, SelectedKeyID string
	FallbackIndex                              int
}

const (
	dimensionColumns = `provider, model, vk_id, rule_id, key_id, fallback`
	readLatency      = `SELECT lat FROM minute WHERE (bucket_unix_min, ` + dimensionColumns + `) = (?, ?, ?, ?, ?, ?, ?)`
	upsertMinute     = `INSERT INTO minute VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (bucket_unix_min, ` + dimensionColumns + `) DO UPDATE SET
    requests = requests + excluded.requests, errors = errors + excluded.errors,
    cancelled = cancelled + excluded.cancelled, prompt_tokens = prompt_tokens + excluded.prompt_tokens,
    completion_tokens = completion_tokens + excluded.completion_tokens, total_tokens = total_tokens + excluded.total_tokens,
    cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens, cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens,
    actual_usd = actual_usd + excluded.actual_usd, equivalent_usd = equivalent_usd + excluded.equivalent_usd,
    saving_usd = saving_usd + excluded.saving_usd, unpriced_actual = unpriced_actual + excluded.unpriced_actual,
    unpriced_equivalent = unpriced_equivalent + excluded.unpriced_equivalent,
    lat = excluded.lat`
)

type minuteKey struct {
	bucket int64
	Dimensions
}

type counts struct {
	requests, errors, cancelled, prompt, completion, tokens int64
	cacheRead, cacheWrite                                   int64
	actualUSD, equivalentUSD, savingUSD                     float64
	unpricedActual, unpricedEquivalent                      int64
}

type tally struct {
	counts
	lat histogram
}

func terminal(status string) bool {
	return status == "success" || status == "error" || status == "cancelled"
}

// Ingest records terminal attempts once within the replay window. In-flight
// rows stay eligible when they are delivered again as terminal attempts.
func (s *Store) Ingest(ctx context.Context, rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	return s.ingest(ctx, rows, "", Cursor{})
}

// IngestPage records a page and advances the named cursor in one transaction.
// On restart, resume strictly after pos using timestamp and ID to break ties.
func (s *Store) IngestPage(ctx context.Context, rows []Row, name string, pos Cursor) error {
	if name == "" {
		return errors.New("request stats cursor name is empty")
	}
	return s.ingest(ctx, rows, name, pos)
}

func (s *Store) ingest(ctx context.Context, rows []Row, cursor string, pos Cursor) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := ingestRows(ctx, tx, rows); err != nil {
			return err
		}
		if cursor != "" {
			_, err := tx.ExecContext(ctx, `INSERT INTO cursor (name, ts, id) VALUES (?, ?, ?)
ON CONFLICT(name) DO UPDATE SET ts = excluded.ts, id = excluded.id`, cursor, pos.Timestamp.UTC().Format(time.RFC3339Nano), pos.ID)
			return err
		}
		return nil
	})
}

func ingestRows(ctx context.Context, tx *sql.Tx, rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	seen, err := tx.PrepareContext(ctx, `INSERT INTO seen (id, ts) VALUES (?, ?) ON CONFLICT(id) DO NOTHING`)
	if err != nil {
		return err
	}
	defer func() { _ = seen.Close() }()
	var unpricedStmt *sql.Stmt
	defer func() {
		if unpricedStmt != nil {
			_ = unpricedStmt.Close()
		}
	}()
	now := time.Now().Unix()
	minutes := make(map[minuteKey]*tally)
	for _, r := range rows {
		if !terminal(r.Status) {
			continue
		}
		if r.ID == "" || r.Timestamp.IsZero() {
			return errors.New("request stats row is missing its ID or timestamp")
		}
		res, err := seen.ExecContext(ctx, r.ID, now)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		k := minuteKey{unixMinute(r.Timestamp), Dimensions{
			Provider: r.Provider, Model: r.Model, VirtualKeyID: value(r.VirtualKeyID),
			RoutingRuleID: value(r.RoutingRuleID), SelectedKeyID: r.SelectedKeyID, FallbackIndex: r.FallbackIndex,
		}}
		a := minutes[k]
		if a == nil {
			a = &tally{}
			minutes[k] = a
		}
		a.requests++
		switch r.Status {
		case "error":
			a.errors++
		case "cancelled":
			a.cancelled++
		case "success":
			if r.Latency != nil {
				a.lat.observe(*r.Latency)
			}
		}
		if t := r.TokenUsage; t != nil {
			a.prompt += t.PromptTokens
			a.completion += t.CompletionTokens
			a.tokens += t.TotalTokens
			cr, cw := t.Cache()
			a.cacheRead += max(0, cr)
			a.cacheWrite += max(0, cw)
		}
		var equivCol sql.NullFloat64
		if c := r.Cost.EquivalentUSD; c != nil && !math.IsNaN(*c) && !math.IsInf(*c, 0) {
			a.equivalentUSD += *c
			equivCol = sql.NullFloat64{Float64: *c, Valid: true}
		} else {
			a.unpricedEquivalent++
		}
		if r.Cost.ActualUSD == nil {
			var settled float64
			err := tx.QueryRowContext(ctx, `SELECT actual_usd FROM pending_settle WHERE id = ?`, r.ID).Scan(&settled)
			if err == nil {
				if _, err := tx.ExecContext(ctx, `DELETE FROM pending_settle WHERE id = ?`, r.ID); err != nil {
					return err
				}
				r.Cost.ActualUSD = &settled
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if c := r.Cost.ActualUSD; c != nil && !math.IsNaN(*c) && !math.IsInf(*c, 0) {
			a.actualUSD += *c
		} else {
			a.unpricedActual++
			if unpricedStmt == nil {
				unpricedStmt, err = tx.PrepareContext(ctx, `
INSERT INTO unpriced_cost (id, ts, bucket_unix_min, provider, model, vk_id, rule_id, key_id, fallback, equivalent_usd)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO NOTHING`)
				if err != nil {
					return err
				}
			}
			if _, err := unpricedStmt.ExecContext(ctx,
				r.ID, now, k.bucket, k.Provider, k.Model, k.VirtualKeyID, k.RoutingRuleID, k.SelectedKeyID, k.FallbackIndex, equivCol); err != nil {
				return err
			}
		}
		if saving := r.Cost.Saving(); !math.IsNaN(saving) && !math.IsInf(saving, 0) {
			a.savingUSD += saving
		}
	}
	return flush(ctx, tx, minutes)
}

func flush(ctx context.Context, tx *sql.Tx, minutes map[minuteKey]*tally) error {
	if len(minutes) == 0 {
		return nil
	}
	read, err := tx.PrepareContext(ctx, readLatency)
	if err != nil {
		return err
	}
	defer func() { _ = read.Close() }()
	upsert, err := tx.PrepareContext(ctx, upsertMinute)
	if err != nil {
		return err
	}
	defer func() { _ = upsert.Close() }()
	for k, a := range minutes {
		key := []any{k.bucket, k.Provider, k.Model, k.VirtualKeyID, k.RoutingRuleID, k.SelectedKeyID, k.FallbackIndex}
		var lat []byte
		if err := read.QueryRowContext(ctx, key...).Scan(&lat); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := a.lat.merge(lat); err != nil {
			return err
		}
		if _, err := upsert.ExecContext(ctx, append(key, a.requests, a.errors, a.cancelled, a.prompt, a.completion,
			a.tokens, a.cacheRead, a.cacheWrite, a.actualUSD, a.equivalentUSD, a.savingUSD,
			a.unpricedActual, a.unpricedEquivalent, a.lat.encode())...); err != nil {
			return err
		}
	}
	return nil
}

func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func unixMinute(t time.Time) int64 { return t.Truncate(time.Minute).Unix() / 60 }

// SettleActualCost applies a late actual charge to the minute bucket recorded when logID was ingested as unpriced.
// If logID is absent or already settled, it is a no-op.
func (s *Store) SettleActualCost(ctx context.Context, logID string, actualUSD float64) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var (
			bucket   int64
			d        Dimensions
			equivCol sql.NullFloat64
		)
		err := tx.QueryRowContext(ctx, `
SELECT bucket_unix_min, provider, model, vk_id, rule_id, key_id, fallback, equivalent_usd
FROM unpriced_cost
WHERE id = ?`, logID).Scan(&bucket, &d.Provider, &d.Model, &d.VirtualKeyID, &d.RoutingRuleID, &d.SelectedKeyID, &d.FallbackIndex, &equivCol)
		if errors.Is(err, sql.ErrNoRows) {
			// If logID has not been ingested into the rollup yet (e.g. settlement beat rollup ingest after
			// RecordCosts), stash it in pending_settle so ingestRows applies it on arrival.
			var seenOne int
			seenErr := tx.QueryRowContext(ctx, `SELECT 1 FROM seen WHERE id = ?`, logID).Scan(&seenOne)
			if errors.Is(seenErr, sql.ErrNoRows) {
				_, insErr := tx.ExecContext(ctx, `
INSERT INTO pending_settle (id, actual_usd, ts) VALUES (?, ?, ?)
ON CONFLICT(id) DO NOTHING`, logID, actualUSD, time.Now().Unix())
				return insErr
			}
			return seenErr
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM unpriced_cost WHERE id = ?`, logID); err != nil {
			return err
		}
		var savingDelta float64
		if equivCol.Valid {
			savingDelta = equivCol.Float64 - actualUSD
		}
		_, err = tx.ExecContext(ctx, `
UPDATE minute
SET actual_usd = actual_usd + ?,
    saving_usd = saving_usd + ?,
    unpriced_actual = MAX(0, unpriced_actual - 1)
WHERE (bucket_unix_min, `+dimensionColumns+`) = (?, ?, ?, ?, ?, ?, ?)`,
			actualUSD, savingDelta, bucket, d.Provider, d.Model, d.VirtualKeyID, d.RoutingRuleID, d.SelectedKeyID, d.FallbackIndex)
		return err
	})
}
