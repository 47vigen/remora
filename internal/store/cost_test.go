package store

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestMigration0014(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	v, err := userVersion(ctx, s.DB())
	if err != nil || v < 14 {
		t.Fatalf("user_version = (%d, %v), want >= 14", v, err)
	}

	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO provider_billing (provider, mode, monthly_fee_usd) VALUES ('p1', 'x', NULL)`); err == nil {
		t.Error("expected CHECK error for invalid billing mode 'x'")
	}
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO provider_billing (provider, mode, monthly_fee_usd) VALUES ('p2', 'subscription', -1)`); err == nil {
		t.Error("expected CHECK error for negative monthly_fee_usd")
	}
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO request_cost (log_id, at, provider, model, key_id, actual_usd, equivalent_usd, actual_state, equivalent_state)
		VALUES ('l1', 1, 'p1', 'm1', 'k1', NULL, NULL, 'x', 'unpriced')`); err == nil {
		t.Error("expected CHECK error for invalid actual_state 'x'")
	}
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO request_cost (log_id, at, provider, model, key_id, actual_usd, equivalent_usd, actual_state, equivalent_state)
		VALUES ('l2', 1, 'p1', 'm1', 'k1', NULL, NULL, 'unpriced', 'x')`); err == nil {
		t.Error("expected CHECK error for invalid equivalent_state 'x'")
	}
}

func TestRecordCostsIdempotent(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	rows := []RequestCost{
		{
			LogID: "r1", At: ts, Provider: "up-a", Model: "m1", KeyID: "k1",
			ActualUSD: new(1.0), EquivalentUSD: new(3.0),
			ActualState: "exact", EquivalentState: "estimated",
		},
		{
			LogID: "r2", At: ts.Add(time.Minute), Provider: "up-a", Model: "m1", KeyID: "k1",
			ActualUSD: nil, EquivalentUSD: new(2.0),
			ActualState: "unpriced", EquivalentState: "estimated",
		},
		{
			LogID: "r3", At: ts.Add(2 * time.Minute), Provider: "up-a", Model: "m1", KeyID: "k1",
			ActualUSD: new(0.5), EquivalentUSD: nil,
			ActualState: "estimated", EquivalentState: "unpriced",
		},
	}

	if err := s.RecordCosts(ctx, rows); err != nil {
		t.Fatalf("first RecordCosts: %v", err)
	}
	if err := s.RecordCosts(ctx, rows); err != nil {
		t.Fatalf("second RecordCosts: %v", err)
	}

	daily, err := s.DailyCosts(ctx, "2026-12-01", "2026-12-01")
	if err != nil {
		t.Fatalf("DailyCosts: %v", err)
	}
	if len(daily) != 1 {
		t.Fatalf("len(daily) = %d, want 1: %+v", len(daily), daily)
	}
	d := daily[0]
	if d.Day != "2026-12-01" || d.Provider != "up-a" || d.Model != "m1" || d.KeyID != "k1" {
		t.Fatalf("daily keys = %+v", d)
	}
	if d.Requests != 3 || d.UnpricedActual != 1 || d.UnpricedEquivalent != 1 {
		t.Errorf("counts = (req:%d, unpA:%d, unpE:%d), want (3, 1, 1)", d.Requests, d.UnpricedActual, d.UnpricedEquivalent)
	}
	if math.Abs(d.ActualUSD-1.5) > 1e-9 || math.Abs(d.EquivalentUSD-5.0) > 1e-9 || math.Abs(d.SavingUSD-2.0) > 1e-9 {
		t.Errorf("sums = (actual:%v, equiv:%v, saving:%v), want (1.5, 5.0, 2.0)", d.ActualUSD, d.EquivalentUSD, d.SavingUSD)
	}

	got, err := s.RequestCosts(ctx, []string{"r1", "r2", "missing"})
	if err != nil {
		t.Fatalf("RequestCosts: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got["r1"].ActualUSD == nil || *got["r1"].ActualUSD != 1.0 || got["r2"].ActualUSD != nil {
		t.Errorf("got = %+v", got)
	}
}

func TestRecordCostsDailyBuckets(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	t1 := time.Date(2026, 12, 1, 23, 59, 59, 0, time.UTC)
	t2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	err := s.RecordCosts(ctx, []RequestCost{
		{
			LogID: "b1", At: t1, Provider: "up-a", Model: "m1", KeyID: "k1",
			ActualUSD: new(1.0), EquivalentUSD: new(1.5),
			ActualState: "exact", EquivalentState: "estimated",
		},
		{
			LogID: "b2", At: t2, Provider: "up-a", Model: "m1", KeyID: "k1",
			ActualUSD: new(2.0), EquivalentUSD: new(3.0),
			ActualState: "exact", EquivalentState: "estimated",
		},
	})
	if err != nil {
		t.Fatalf("RecordCosts: %v", err)
	}
	daily, err := s.DailyCosts(ctx, "2026-12-01", "2026-12-02")
	if err != nil {
		t.Fatalf("DailyCosts: %v", err)
	}
	if len(daily) != 2 || daily[0].Day != "2026-12-01" || daily[1].Day != "2026-12-02" {
		t.Fatalf("daily = %+v, want two UTC day buckets", daily)
	}
}

func TestRecordCostsKeepsGeneration(t *testing.T) {
	ctx := context.Background()
	s := openSealed(t)
	if err := s.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	snapBefore := s.snap.Load()
	if snapBefore == nil {
		t.Fatal("expected non-nil snapshot")
	}

	var genBefore int64
	if err := s.Read(ctx, func(tx *Tx) error {
		var err error
		genBefore, err = tx.Generation(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	err := s.RecordCosts(ctx, []RequestCost{{
		LogID: "g1", At: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		Provider: "up-a", Model: "m1", KeyID: "k1",
		ActualUSD: new(0.1), EquivalentUSD: new(0.2),
		ActualState: "exact", EquivalentState: "estimated",
	}})
	if err != nil {
		t.Fatalf("RecordCosts: %v", err)
	}

	var genAfter int64
	if err := s.Read(ctx, func(tx *Tx) error {
		var err error
		genAfter, err = tx.Generation(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if genAfter != genBefore {
		t.Errorf("generation changed from %d to %d", genBefore, genAfter)
	}
	if snapAfter := s.snap.Load(); snapAfter != snapBefore {
		t.Errorf("snapshot pointer changed (%p -> %p); RecordCosts must not call Refresh", snapBefore, snapAfter)
	}
}

func TestSetBillingsReplaces(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	write(t, s, func(ctx context.Context, tx *Tx) error {
		return tx.SetBillings(ctx, []Billing{
			{Provider: "a", Mode: "free"},
			{Provider: "b", Mode: "subscription", MonthlyFeeUSD: new(20.0)},
		})
	})
	write(t, s, func(ctx context.Context, tx *Tx) error {
		return tx.SetBillings(ctx, []Billing{
			{Provider: "b", Mode: "subscription", MonthlyFeeUSD: new(20.0)},
		})
	})

	got, err := s.Billings(ctx)
	if err != nil {
		t.Fatalf("Billings: %v", err)
	}
	want := []Billing{{Provider: "b", Mode: "subscription", MonthlyFeeUSD: new(20.0)}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Billings = %+v, want %+v", got, want)
	}
}

func TestReplaceCatalogAtomic(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	t1 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	initial := []CatalogEntry{
		{Source: "openai", Model: "gpt-x1", Input: 2, Output: 8, CacheRead: new(0.5), CacheWrite: new(2.5)},
	}
	if err := s.ReplaceCatalog(ctx, initial, t1); err != nil {
		t.Fatalf("initial ReplaceCatalog: %v", err)
	}

	t2 := t1.Add(time.Hour)
	dup := []CatalogEntry{
		{Source: "anthropic", Model: "claude-x", Input: 3, Output: 15},
		{Source: "anthropic", Model: "claude-x", Input: 4, Output: 20},
	}
	if err := s.ReplaceCatalog(ctx, dup, t2); err == nil {
		t.Fatal("expected error on duplicate primary key in ReplaceCatalog")
	}

	got, gotTime, err := s.Catalog(ctx)
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if !gotTime.Equal(t1) || !reflect.DeepEqual(got, initial) {
		t.Errorf("Catalog = (%+v, %v), want (%+v, %v)", got, gotTime, initial, t1)
	}
}

func TestDeleteProviderDropsBillingAndOverrides(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	write(t, s, func(ctx context.Context, tx *Tx) error {
		if err := tx.PutProvider(ctx, Provider{Name: "up-a", Kind: KindOpenAICompatible, BaseURL: "https://example.invalid/v1"}); err != nil {
			return err
		}
		if err := tx.PutProvider(ctx, Provider{Name: "up-b", Kind: KindOpenAICompatible, BaseURL: "https://example.invalid/v1"}); err != nil {
			return err
		}
		if err := tx.SetBillings(ctx, []Billing{
			{Provider: "up-a", Mode: "free"},
			{Provider: "up-b", Mode: "metered"},
		}); err != nil {
			return err
		}
		return tx.SetPriceOverrides(ctx, []PriceOverride{
			{Provider: "up-a", Model: "m1", PriceAs: "openai/gpt-x1"},
			{Provider: "up-b", Model: "m2", PriceAs: "openai/gpt-x1"},
		})
	})

	write(t, s, func(ctx context.Context, tx *Tx) error {
		return tx.DeleteProvider(ctx, "up-a")
	})

	billings, err := s.Billings(ctx)
	if err != nil {
		t.Fatalf("Billings: %v", err)
	}
	if !reflect.DeepEqual(billings, []Billing{{Provider: "up-b", Mode: "metered"}}) {
		t.Errorf("Billings = %+v, want only up-b", billings)
	}
	overrides, err := s.PriceOverrides(ctx)
	if err != nil {
		t.Fatalf("PriceOverrides: %v", err)
	}
	if !reflect.DeepEqual(overrides, []PriceOverride{{Provider: "up-b", Model: "m2", PriceAs: "openai/gpt-x1"}}) {
		t.Errorf("PriceOverrides = %+v, want only up-b", overrides)
	}
}

func TestPruneRequestCost(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	t1 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 11, 25, 0, 0, 1, 0, time.UTC)
	err := s.RecordCosts(ctx, []RequestCost{
		{LogID: "old", At: t1, Provider: "up-a", Model: "m1", KeyID: "k1", ActualUSD: new(1.0), EquivalentUSD: new(1.0), ActualState: "exact", EquivalentState: "estimated"},
		{LogID: "boundary", At: t2, Provider: "up-a", Model: "m1", KeyID: "k1", ActualUSD: new(2.0), EquivalentUSD: new(2.0), ActualState: "exact", EquivalentState: "estimated"},
		{LogID: "new", At: t3, Provider: "up-a", Model: "m1", KeyID: "k1", ActualUSD: new(3.0), EquivalentUSD: new(3.0), ActualState: "exact", EquivalentState: "estimated"},
	})
	if err != nil {
		t.Fatalf("RecordCosts: %v", err)
	}
	if err := s.PruneRequestCost(ctx, t2); err != nil {
		t.Fatalf("PruneRequestCost: %v", err)
	}

	got, err := s.RequestCosts(ctx, []string{"old", "boundary", "new"})
	if err != nil {
		t.Fatalf("RequestCosts: %v", err)
	}
	if _, ok := got["old"]; ok {
		t.Errorf("old row should have been pruned")
	}
	if _, ok := got["boundary"]; !ok {
		t.Errorf("boundary row at before should be kept")
	}
	if _, ok := got["new"]; !ok {
		t.Errorf("new row after before should be kept")
	}

	daily, err := s.DailyCosts(ctx, "2026-11-01", "2026-11-30")
	if err != nil {
		t.Fatalf("DailyCosts: %v", err)
	}
	if len(daily) != 2 || daily[0].Requests != 1 || daily[1].Requests != 2 {
		t.Errorf("cost_daily must remain untouched after prune: %+v", daily)
	}
}

func TestWriteWithUndoRestoresBillingAndOverrides(t *testing.T) {
	ctx := context.Background()
	s := openSealed(t)

	fee := 20.0
	if err := s.Write(ctx, func(tx *Tx) error {
		if err := tx.PutProvider(ctx, Provider{Name: "up-a", Kind: KindOpenAICompatible, BaseURL: "https://example.invalid/v1"}); err != nil {
			return err
		}
		if err := tx.SetBillings(ctx, []Billing{
			{Provider: "codex", Mode: "subscription", MonthlyFeeUSD: &fee},
			{Provider: "up-a", Mode: "free"},
		}); err != nil {
			return err
		}
		return tx.SetPriceOverrides(ctx, []PriceOverride{
			{Provider: "up-a", Model: "m1", PriceAs: "openai/gpt-x1"},
		})
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Modify billing and overrides and delete provider inside WriteWithUndo, then Undo.
	pending, err := s.WriteWithUndo(ctx, func(tx *Tx) error {
		if err := tx.SetBillings(ctx, []Billing{{Provider: "codex", Mode: "metered"}}); err != nil {
			return err
		}
		if err := tx.SetPriceOverrides(ctx, nil); err != nil {
			return err
		}
		return tx.DeleteProvider(ctx, "up-a")
	})
	if err != nil {
		t.Fatalf("WriteWithUndo: %v", err)
	}
	if err := pending.Undo(ctx); err != nil {
		t.Fatalf("Undo: %v", err)
	}

	gotBillings, err := s.Billings(ctx)
	if err != nil {
		t.Fatalf("Billings: %v", err)
	}
	wantBillings := []Billing{
		{Provider: "codex", Mode: "subscription", MonthlyFeeUSD: &fee},
		{Provider: "up-a", Mode: "free"},
	}
	if !reflect.DeepEqual(gotBillings, wantBillings) {
		t.Errorf("Billings after undo = %+v, want %+v", gotBillings, wantBillings)
	}
	gotOverrides, err := s.PriceOverrides(ctx)
	if err != nil {
		t.Fatalf("PriceOverrides: %v", err)
	}
	wantOverrides := []PriceOverride{{Provider: "up-a", Model: "m1", PriceAs: "openai/gpt-x1"}}
	if !reflect.DeepEqual(gotOverrides, wantOverrides) {
		t.Errorf("PriceOverrides after undo = %+v, want %+v", gotOverrides, wantOverrides)
	}
}

func TestSettleRequestCost(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	ts := time.Date(2026, 12, 3, 14, 30, 0, 0, time.UTC)
	if err := s.RecordCosts(ctx, []RequestCost{
		{
			LogID: "unp-with-eq", At: ts, Provider: "sp", Model: "m1", KeyID: "k1",
			ActualUSD: nil, EquivalentUSD: new(0.010),
			ActualState: "unpriced", EquivalentState: "exact",
		},
		{
			LogID: "unp-no-eq", At: ts.Add(time.Minute), Provider: "sp", Model: "m1", KeyID: "k1",
			ActualUSD: nil, EquivalentUSD: nil,
			ActualState: "unpriced", EquivalentState: "unpriced",
		},
		{
			LogID: "already-priced", At: ts.Add(2 * time.Minute), Provider: "sp", Model: "m1", KeyID: "k1",
			ActualUSD: new(0.002), EquivalentUSD: new(0.005),
			ActualState: "exact", EquivalentState: "exact",
		},
	}); err != nil {
		t.Fatalf("RecordCosts: %v", err)
	}

	// Missing log ID returns ErrNotFound.
	if settled, err := s.SettleRequestCost(ctx, "missing", 0.001, "exact"); settled || !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: got (%v, %v), want (false, ErrNotFound)", settled, err)
	}

	// Already priced row is a no-op.
	if settled, err := s.SettleRequestCost(ctx, "already-priced", 0.999, "exact"); settled || err != nil {
		t.Fatalf("already-priced: got (%v, %v), want (false, nil)", settled, err)
	}

	// Settle unp-with-eq: actual +0.004, saving +(0.010-0.004)=+0.006, unpriced_actual -1.
	if settled, err := s.SettleRequestCost(ctx, "unp-with-eq", 0.004, "exact"); !settled || err != nil {
		t.Fatalf("settle unp-with-eq: got (%v, %v), want (true, nil)", settled, err)
	}

	// Idempotent repeat does not double-count.
	if settled, err := s.SettleRequestCost(ctx, "unp-with-eq", 0.004, "exact"); settled || err != nil {
		t.Fatalf("repeat unp-with-eq: got (%v, %v), want (false, nil)", settled, err)
	}

	// Settle unp-no-eq: actual +0.003, saving +0 (no equivalent), unpriced_actual -1.
	if settled, err := s.SettleRequestCost(ctx, "unp-no-eq", 0.003, "exact"); !settled || err != nil {
		t.Fatalf("settle unp-no-eq: got (%v, %v), want (true, nil)", settled, err)
	}

	got, err := s.RequestCosts(ctx, []string{"unp-with-eq", "unp-no-eq", "already-priced"})
	if err != nil {
		t.Fatalf("RequestCosts: %v", err)
	}
	if got["unp-with-eq"].ActualUSD == nil || math.Abs(*got["unp-with-eq"].ActualUSD-0.004) > 1e-12 || got["unp-with-eq"].ActualState != "exact" {
		t.Fatalf("unp-with-eq = %+v", got["unp-with-eq"])
	}
	if got["unp-no-eq"].ActualUSD == nil || math.Abs(*got["unp-no-eq"].ActualUSD-0.003) > 1e-12 || got["unp-no-eq"].ActualState != "exact" {
		t.Fatalf("unp-no-eq = %+v", got["unp-no-eq"])
	}
	if got["already-priced"].ActualUSD == nil || math.Abs(*got["already-priced"].ActualUSD-0.002) > 1e-12 {
		t.Fatalf("already-priced changed: %+v", got["already-priced"])
	}

	daily, err := s.DailyCosts(ctx, "2026-12-03", "2026-12-03")
	if err != nil {
		t.Fatalf("DailyCosts: %v", err)
	}
	if len(daily) != 1 {
		t.Fatalf("len(daily) = %d, want 1", len(daily))
	}
	d := daily[0]
	// Totals: actual = 0.002 + 0.004 + 0.003 = 0.009
	// equiv = 0.005 + 0.010 = 0.015
	// saving = (0.005-0.002) + (0.010-0.004) + 0 = 0.009
	// unpriced_actual = 0, unpriced_equivalent = 1
	if d.Requests != 3 || d.UnpricedActual != 0 || d.UnpricedEquivalent != 1 {
		t.Errorf("counts = (req:%d, unpA:%d, unpE:%d), want (3, 0, 1)", d.Requests, d.UnpricedActual, d.UnpricedEquivalent)
	}
	if math.Abs(d.ActualUSD-0.009) > 1e-12 || math.Abs(d.EquivalentUSD-0.015) > 1e-12 || math.Abs(d.SavingUSD-0.009) > 1e-12 {
		t.Errorf("sums = (actual:%v, equiv:%v, saving:%v), want (0.009, 0.015, 0.009)", d.ActualUSD, d.EquivalentUSD, d.SavingUSD)
	}
}
