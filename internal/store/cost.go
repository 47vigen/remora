package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Billing is a stored billing mode override and optional monthly fee for a provider.
type Billing struct {
	Provider      string
	Mode          string
	MonthlyFeeUSD *float64
}

// PriceOverride maps a provider's model to a "<source>/<model>" entry in the price catalogue.
type PriceOverride struct {
	Provider, Model, PriceAs string
}

// CatalogEntry is one priced model from the daily price catalogue (USD per 1M tokens).
type CatalogEntry struct {
	Source, Model         string
	Input, Output         float64
	CacheRead, CacheWrite *float64
}

// RequestCost records the actual and equivalent USD costs and states for a terminal request log row.
type RequestCost struct {
	LogID           string
	At              time.Time
	Provider        string
	Model           string
	KeyID           string
	ActualUSD       *float64 // nil = unpriced
	EquivalentUSD   *float64 // nil = unpriced
	ActualState     string
	EquivalentState string
}

// Saving returns equivalent - actual when both sides are priced, else 0.
func (c RequestCost) Saving() float64 {
	if c.ActualUSD == nil || c.EquivalentUSD == nil {
		return 0
	}
	return *c.EquivalentUSD - *c.ActualUSD
}

// DailyCost is one UTC day bucket of aggregated request costs.
type DailyCost struct {
	Day                string
	Provider           string
	Model              string
	KeyID              string
	Requests           int64
	ActualUSD          float64
	EquivalentUSD      float64
	SavingUSD          float64
	UnpricedActual     int64
	UnpricedEquivalent int64
}

func nullFloat(v *float64) sql.NullFloat64 {
	if v == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *v, Valid: true}
}

func ptrFloat(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	return new(v.Float64)
}

// Billings lists stored provider billing overrides ordered by provider name.
func (s *Store) Billings(ctx context.Context) ([]Billing, error) {
	return loadBillings(ctx, s.db)
}

// Billings lists stored provider billing overrides visible in this transaction.
func (tx *Tx) Billings(ctx context.Context) ([]Billing, error) {
	return loadBillings(ctx, tx.tx)
}

func loadBillings(ctx context.Context, q dbtx) ([]Billing, error) {
	rows, err := q.QueryContext(ctx, "SELECT provider, mode, monthly_fee_usd FROM provider_billing ORDER BY provider")
	if err != nil {
		return nil, fmt.Errorf("store: billings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Billing
	for rows.Next() {
		var (
			b   Billing
			fee sql.NullFloat64
		)
		if err := rows.Scan(&b.Provider, &b.Mode, &fee); err != nil {
			return nil, fmt.Errorf("store: billings: %w", err)
		}
		b.MonthlyFeeUSD = ptrFloat(fee)
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: billings: %w", err)
	}
	return out, nil
}

// SetBillings replaces all stored provider billing overrides.
func (tx *Tx) SetBillings(ctx context.Context, items []Billing) error {
	if _, err := tx.tx.ExecContext(ctx, "DELETE FROM provider_billing"); err != nil {
		return fmt.Errorf("store: clear billings: %w", err)
	}
	if len(items) == 0 {
		return nil
	}
	stmt, err := tx.tx.PrepareContext(ctx, "INSERT INTO provider_billing (provider, mode, monthly_fee_usd) VALUES (?, ?, ?)")
	if err != nil {
		return fmt.Errorf("store: prepare billing insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, b := range items {
		if _, err := stmt.ExecContext(ctx, b.Provider, b.Mode, nullFloat(b.MonthlyFeeUSD)); err != nil {
			return fmt.Errorf("store: insert billing %q: %w", b.Provider, mapErr(err))
		}
	}
	return nil
}

// PriceOverrides lists stored price overrides ordered by provider and model.
func (s *Store) PriceOverrides(ctx context.Context) ([]PriceOverride, error) {
	return loadPriceOverrides(ctx, s.db)
}

// PriceOverrides lists stored price overrides visible in this transaction.
func (tx *Tx) PriceOverrides(ctx context.Context) ([]PriceOverride, error) {
	return loadPriceOverrides(ctx, tx.tx)
}

func loadPriceOverrides(ctx context.Context, q dbtx) ([]PriceOverride, error) {
	rows, err := q.QueryContext(ctx, "SELECT provider, model, price_as FROM price_override ORDER BY provider, model")
	if err != nil {
		return nil, fmt.Errorf("store: price overrides: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []PriceOverride
	for rows.Next() {
		var o PriceOverride
		if err := rows.Scan(&o.Provider, &o.Model, &o.PriceAs); err != nil {
			return nil, fmt.Errorf("store: price overrides: %w", err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: price overrides: %w", err)
	}
	return out, nil
}

// SetPriceOverrides replaces all stored price overrides.
func (tx *Tx) SetPriceOverrides(ctx context.Context, items []PriceOverride) error {
	if _, err := tx.tx.ExecContext(ctx, "DELETE FROM price_override"); err != nil {
		return fmt.Errorf("store: clear price overrides: %w", err)
	}
	if len(items) == 0 {
		return nil
	}
	stmt, err := tx.tx.PrepareContext(ctx, "INSERT INTO price_override (provider, model, price_as) VALUES (?, ?, ?)")
	if err != nil {
		return fmt.Errorf("store: prepare price override insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, o := range items {
		if _, err := stmt.ExecContext(ctx, o.Provider, o.Model, o.PriceAs); err != nil {
			return fmt.Errorf("store: insert price override %s/%s: %w", o.Provider, o.Model, mapErr(err))
		}
	}
	return nil
}

// Catalog returns the stored price catalogue and its newest fetched_at timestamp.
func (s *Store) Catalog(ctx context.Context) ([]CatalogEntry, time.Time, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT source, model, input, output, cache_read, cache_write, fetched_at FROM price_catalog ORDER BY source, model")
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("store: catalog: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var (
		out     []CatalogEntry
		newest  int64
		hasRows bool
	)
	for rows.Next() {
		var (
			e         CatalogEntry
			cr, cw    sql.NullFloat64
			fetchedAt int64
		)
		if err := rows.Scan(&e.Source, &e.Model, &e.Input, &e.Output, &cr, &cw, &fetchedAt); err != nil {
			return nil, time.Time{}, fmt.Errorf("store: catalog: %w", err)
		}
		e.CacheRead = ptrFloat(cr)
		e.CacheWrite = ptrFloat(cw)
		out = append(out, e)
		if !hasRows || fetchedAt > newest {
			newest = fetchedAt
			hasRows = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, fmt.Errorf("store: catalog: %w", err)
	}
	var ts time.Time
	if hasRows && newest != 0 {
		ts = time.Unix(0, newest).UTC()
	}
	return out, ts, nil
}

// ReplaceCatalog atomically replaces the price catalogue in one transaction without triggering a snapshot refresh.
func (s *Store) ReplaceCatalog(ctx context.Context, entries []CatalogEntry, fetchedAt time.Time) error {
	var ts int64
	if !fetchedAt.IsZero() {
		ts = fetchedAt.UnixNano()
	}
	return s.write(ctx, func(tx *Tx) error {
		if _, err := tx.tx.ExecContext(ctx, "DELETE FROM price_catalog"); err != nil {
			return fmt.Errorf("clear price_catalog: %w", err)
		}
		if len(entries) == 0 {
			return nil
		}
		stmt, err := tx.tx.PrepareContext(ctx,
			"INSERT INTO price_catalog (source, model, input, output, cache_read, cache_write, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
		if err != nil {
			return fmt.Errorf("prepare price_catalog insert: %w", err)
		}
		defer func() { _ = stmt.Close() }()
		for _, e := range entries {
			if _, err := stmt.ExecContext(ctx, e.Source, e.Model, e.Input, e.Output, nullFloat(e.CacheRead), nullFloat(e.CacheWrite), ts); err != nil {
				return fmt.Errorf("insert %s/%s: %w", e.Source, e.Model, mapErr(err))
			}
		}
		return nil
	})
}

// RecordCosts inserts each row with ON CONFLICT(log_id) DO NOTHING and adds it to cost_daily only when RowsAffected
// is 1, in one transaction through s.write (no snapshot Refresh: the feed calls this every flush).
func (s *Store) RecordCosts(ctx context.Context, rows []RequestCost) error {
	if len(rows) == 0 {
		return nil
	}
	return s.write(ctx, func(tx *Tx) error {
		insStmt, err := tx.tx.PrepareContext(ctx, `
INSERT INTO request_cost (log_id, at, provider, model, key_id, actual_usd, equivalent_usd, actual_state, equivalent_state)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(log_id) DO NOTHING`)
		if err != nil {
			return fmt.Errorf("prepare request_cost insert: %w", err)
		}
		defer func() { _ = insStmt.Close() }()

		dailyStmt, err := tx.tx.PrepareContext(ctx, `
INSERT INTO cost_daily (day, provider, model, key_id, requests, actual_usd, equivalent_usd, saving_usd, unpriced_actual, unpriced_equivalent)
VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?, ?)
ON CONFLICT(day, provider, model, key_id) DO UPDATE SET
  requests = requests + 1,
  actual_usd = actual_usd + excluded.actual_usd,
  equivalent_usd = equivalent_usd + excluded.equivalent_usd,
  saving_usd = saving_usd + excluded.saving_usd,
  unpriced_actual = unpriced_actual + excluded.unpriced_actual,
  unpriced_equivalent = unpriced_equivalent + excluded.unpriced_equivalent`)
		if err != nil {
			return fmt.Errorf("prepare cost_daily upsert: %w", err)
		}
		defer func() { _ = dailyStmt.Close() }()

		for _, r := range rows {
			res, err := insStmt.ExecContext(ctx,
				r.LogID, r.At.UnixNano(), r.Provider, r.Model, r.KeyID,
				nullFloat(r.ActualUSD), nullFloat(r.EquivalentUSD), r.ActualState, r.EquivalentState)
			if err != nil {
				return fmt.Errorf("insert request_cost %q: %w", r.LogID, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("rows affected request_cost %q: %w", r.LogID, err)
			}
			if n != 1 {
				continue
			}
			var (
				actualUSD, equivUSD           float64
				unpricedActual, unpricedEquiv int64
			)
			if r.ActualUSD != nil {
				actualUSD = *r.ActualUSD
			} else {
				unpricedActual = 1
			}
			if r.EquivalentUSD != nil {
				equivUSD = *r.EquivalentUSD
			} else {
				unpricedEquiv = 1
			}
			day := r.At.UTC().Format("2006-01-02")
			if _, err := dailyStmt.ExecContext(ctx,
				day, r.Provider, r.Model, r.KeyID, actualUSD, equivUSD, r.Saving(), unpricedActual, unpricedEquiv); err != nil {
				return fmt.Errorf("upsert cost_daily %s/%s/%s: %w", day, r.Provider, r.Model, err)
			}
		}
		return nil
	})
}

const requestCostBatchSize = 500

// RequestCosts loads request_cost rows by log id. Missing ids are omitted.
func (s *Store) RequestCosts(ctx context.Context, ids []string) (map[string]RequestCost, error) {
	out := make(map[string]RequestCost, len(ids))
	for chunk := range slices.Chunk(ids, requestCostBatchSize) {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		//nolint:gosec // G201: placeholders contains only comma-separated question marks.
		query := "SELECT log_id, at, provider, model, key_id, actual_usd, equivalent_usd, actual_state, equivalent_state FROM request_cost WHERE log_id IN (" + placeholders + ")"
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("store: request costs: %w", err)
		}
		for rows.Next() {
			var (
				c             RequestCost
				atNS          int64
				actual, equiv sql.NullFloat64
			)
			if err := rows.Scan(&c.LogID, &atNS, &c.Provider, &c.Model, &c.KeyID, &actual, &equiv, &c.ActualState, &c.EquivalentState); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("store: request costs: %w", err)
			}
			c.At = time.Unix(0, atNS).UTC()
			c.ActualUSD = ptrFloat(actual)
			c.EquivalentUSD = ptrFloat(equiv)
			out[c.LogID] = c
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("store: request costs: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

// PruneRequestCost deletes request_cost rows strictly before before, leaving cost_daily untouched.
func (s *Store) PruneRequestCost(ctx context.Context, before time.Time) error {
	return s.write(ctx, func(tx *Tx) error {
		if _, err := tx.tx.ExecContext(ctx, "DELETE FROM request_cost WHERE at < ?", before.UnixNano()); err != nil {
			return fmt.Errorf("prune request_cost: %w", err)
		}
		return nil
	})
}

// DailyCosts returns daily cost buckets within [from, to] (UTC YYYY-MM-DD; empty bounds are open).
func (s *Store) DailyCosts(ctx context.Context, from, to string) ([]DailyCost, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT day, provider, model, key_id, requests, actual_usd, equivalent_usd, saving_usd, unpriced_actual, unpriced_equivalent
FROM cost_daily
WHERE (? = '' OR day >= ?) AND (? = '' OR day <= ?)
ORDER BY day, provider, model, key_id`, from, from, to, to)
	if err != nil {
		return nil, fmt.Errorf("store: daily costs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []DailyCost
	for rows.Next() {
		var d DailyCost
		if err := rows.Scan(&d.Day, &d.Provider, &d.Model, &d.KeyID,
			&d.Requests, &d.ActualUSD, &d.EquivalentUSD, &d.SavingUSD, &d.UnpricedActual, &d.UnpricedEquivalent); err != nil {
			return nil, fmt.Errorf("store: daily costs: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: daily costs: %w", err)
	}
	return out, nil
}

// SettleRequestCost records a late actual charge for an unpriced request_cost row and updates cost_daily in one
// transaction. Returns (false, ErrNotFound) when logID does not exist and (false, nil) when it is already priced.
func (s *Store) SettleRequestCost(ctx context.Context, logID string, actualUSD float64, state string) (bool, error) {
	var settled bool
	err := s.write(ctx, func(tx *Tx) error {
		var (
			atNS        int64
			provider    string
			model       string
			keyID       string
			actualCol   sql.NullFloat64
			equivCol    sql.NullFloat64
			actualState string
		)
		err := tx.tx.QueryRowContext(ctx, `
SELECT at, provider, model, key_id, actual_usd, equivalent_usd, actual_state
FROM request_cost
WHERE log_id = ?`, logID).Scan(&atNS, &provider, &model, &keyID, &actualCol, &equivCol, &actualState)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("select request_cost %q: %w", logID, err)
		}
		if actualCol.Valid || actualState != "unpriced" {
			return nil
		}
		if _, err := tx.tx.ExecContext(ctx, `
UPDATE request_cost
SET actual_usd = ?, actual_state = ?
WHERE log_id = ?`, actualUSD, state, logID); err != nil {
			return fmt.Errorf("update request_cost %q: %w", logID, err)
		}
		var savingDelta float64
		if equivCol.Valid {
			savingDelta = equivCol.Float64 - actualUSD
		}
		day := time.Unix(0, atNS).UTC().Format("2006-01-02")
		if _, err := tx.tx.ExecContext(ctx, `
UPDATE cost_daily
SET actual_usd = actual_usd + ?,
    saving_usd = saving_usd + ?,
    unpriced_actual = MAX(0, unpriced_actual - 1)
WHERE day = ? AND provider = ? AND model = ? AND key_id = ?`,
			actualUSD, savingDelta, day, provider, model, keyID); err != nil {
			return fmt.Errorf("update cost_daily %s/%s/%s: %w", day, provider, model, err)
		}
		settled = true
		return nil
	})
	return settled, err
}
