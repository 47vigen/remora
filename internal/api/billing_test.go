package api

import (
	"context"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/cost"
	"github.com/47vigen/remora/internal/engine/cliproxyapi"
	"github.com/47vigen/remora/internal/store"
)

type spyPricer struct {
	*cost.Pricer
	refreshes int
}

func (s *spyPricer) Refresh(ctx context.Context) error {
	s.refreshes++
	return s.Pricer.Refresh(ctx)
}

func newBillingTestEnv(t *testing.T) (*testEnv, *store.Store, *spyPricer) {
	t.Helper()
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "remora.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	env := newTestEnv(t)
	if _, err := env.providers.Create(ctx, Provider{Name: "up-a", Kind: "openai-compatible", BaseURL: "http://up.test/v1"}); err != nil {
		t.Fatal(err)
	}
	pricer := &spyPricer{
		Pricer: cost.New(cost.Deps{
			Providers: func(ctx context.Context) ([]store.Provider, error) {
				ps, err := env.providers.List(ctx)
				if err != nil {
					return nil, err
				}
				out := make([]store.Provider, 0, len(ps))
				for _, p := range ps {
					out = append(out, store.Provider{Name: p.Name, Kind: store.ProviderKind(p.Kind), Type: p.Type})
				}
				return out, nil
			},
			Billings:  st.Billings,
			Overrides: st.PriceOverrides,
		}),
	}
	if err := pricer.Pricer.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	env.server.d.Costs = NewCosts(st)
	env.server.d.Pricer = pricer
	return env, st, pricer
}

func TestGetBillingDefaults(t *testing.T) {
	env, st, pricer := newBillingTestEnv(t)
	ctx := t.Context()

	code, body := env.do(t, env.client, http.MethodGet, "/api/billing", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/billing = %d %s", code, body)
	}
	var got gen.BillingList
	decode(t, body, &got)

	if !slices.IsSortedFunc(got.Items, func(a, b gen.BillingItem) int { return cmpString(a.Provider, b.Provider) }) {
		t.Fatalf("billing items not sorted: %+v", got.Items)
	}
	byProvider := map[string]gen.BillingItem{}
	for _, it := range got.Items {
		byProvider[it.Provider] = it
	}
	if len(byProvider) != len(cliproxyapi.Providers())+1 {
		t.Fatalf("providers count = %d, want %d", len(byProvider), len(cliproxyapi.Providers())+1)
	}
	if c := byProvider["codex"]; c.Mode != gen.BillingModeSubscription || !c.Default || c.MonthlyFeeUsd != nil {
		t.Errorf("codex default = %+v", c)
	}
	if u := byProvider["up-a"]; u.Mode != gen.BillingModeMetered || !u.Default || u.MonthlyFeeUsd != nil {
		t.Errorf("up-a default = %+v", u)
	}

	if err := st.Write(ctx, func(tx *store.Tx) error {
		return tx.SetBillings(ctx, []store.Billing{{Provider: "up-a", Mode: "free"}})
	}); err != nil {
		t.Fatal(err)
	}
	if err := pricer.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	code, body = env.do(t, env.client, http.MethodGet, "/api/billing", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/billing = %d %s", code, body)
	}
	decode(t, body, &got)
	for _, it := range got.Items {
		if it.Provider == "up-a" {
			if it.Mode != gen.BillingModeFree || it.Default || it.MonthlyFeeUsd != nil {
				t.Errorf("up-a free override = %+v", it)
			}
		}
	}
}

func TestPutBilling(t *testing.T) {
	env, st, pricer := newBillingTestEnv(t)
	ctx := t.Context()

	for _, tc := range []struct {
		name, body, wantMsg string
	}{
		{
			"fee on metered",
			`{"items":[{"provider":"up-a","mode":"metered","monthly_fee_usd":10}]}`,
			"monthly_fee_usd applies to subscription billing only",
		},
		{
			"unknown provider",
			`{"items":[{"provider":"nope","mode":"metered"}]}`,
			`provider "nope" is not a provider or a subscription provider`,
		},
		{
			"surplus refused",
			`{"items":[{"provider":"up-a","mode":"surplus"}]}`,
			`mode must be one of metered, subscription, free; got "surplus"`,
		},
		{
			"bad mode",
			`{"items":[{"provider":"up-a","mode":"bogus"}]}`,
			`mode must be one of metered, subscription, free; got "bogus"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := env.do(t, env.client, http.MethodPut, "/api/billing", tc.body)
			if code != http.StatusBadRequest || errCode(t, body) != "invalid_request" {
				t.Fatalf("PUT /api/billing = %d %s, want 400 invalid_request", code, body)
			}
			var e gen.Error
			decode(t, body, &e)
			if e.Error.Message != tc.wantMsg {
				t.Errorf("message = %q, want %q", e.Error.Message, tc.wantMsg)
			}
		})
	}

	// Default items are dropped; non-default items are stored and Refresh is called.
	beforeRefreshes := pricer.refreshes
	code, body := env.do(t, env.client, http.MethodPut, "/api/billing", `{
		"items":[
			{"provider":"up-a","mode":"metered"},
			{"provider":"codex","mode":"subscription"},
			{"provider":"grok","mode":"subscription","monthly_fee_usd":30},
			{"provider":"claude","mode":"free"}
		]
	}`)
	if code != http.StatusOK {
		t.Fatalf("PUT /api/billing = %d %s", code, body)
	}
	if pricer.refreshes != beforeRefreshes+1 {
		t.Errorf("Refresh calls = %d, want %d", pricer.refreshes, beforeRefreshes+1)
	}
	stored, err := st.Billings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 || stored[0].Provider != "claude" || stored[1].Provider != "grok" ||
		stored[1].MonthlyFeeUSD == nil || *stored[1].MonthlyFeeUSD != 30 {
		t.Errorf("stored billings = %+v, want only claude and grok", stored)
	}
	mode, fee := pricer.Mode("grok")
	if mode != cost.ModeSubscription || fee == nil || *fee != 30 {
		t.Errorf("pricer.Mode(grok) = (%v, %v), want subscription/30", mode, fee)
	}
}

func TestBillingHistory(t *testing.T) {
	env, st, _ := newBillingTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	env.server.now = func() time.Time { return now }

	// Set codex fee = 30; history must still report per-request numbers only without the fee.
	code, body := env.do(t, env.client, http.MethodPut, "/api/billing",
		`{"items":[{"provider":"codex","mode":"subscription","monthly_fee_usd":30}]}`)
	if code != http.StatusOK {
		t.Fatalf("PUT /api/billing = %d %s", code, body)
	}

	if err := st.RecordCosts(ctx, []store.RequestCost{
		{
			LogID: "old", At: time.Date(2025, 12, 15, 10, 0, 0, 0, time.UTC),
			Provider: "codex", Model: "gpt-x1", ActualUSD: new(0.0), EquivalentUSD: new(9.0),
			ActualState: "exact", EquivalentState: "exact",
		},
		{
			LogID: "m1a", At: time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC),
			Provider: "codex", Model: "gpt-x1", ActualUSD: new(0.0), EquivalentUSD: new(2.5),
			ActualState: "exact", EquivalentState: "exact",
		},
		{
			LogID: "m1b", At: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
			Provider: "codex", Model: "gpt-x2", ActualUSD: new(0.0), EquivalentUSD: nil,
			ActualState: "exact", EquivalentState: "unpriced",
		},
		{
			LogID: "m2a", At: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
			Provider: "up-a", Model: "gpt-x1", ActualUSD: new(1.25), EquivalentUSD: new(2.0),
			ActualState: "estimated", EquivalentState: "exact",
		},
	}); err != nil {
		t.Fatal(err)
	}

	code, body = env.do(t, env.client, http.MethodGet, "/api/billing", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/billing = %d %s", code, body)
	}
	var got gen.BillingList
	decode(t, body, &got)

	if len(got.History) != 2 {
		t.Fatalf("history len = %d (%+v), want 2", len(got.History), got.History)
	}
	// Newest month first (2026-12, then 2026-11); 2025-12 is outside the 12-month window.
	h0, h1 := got.History[0], got.History[1]
	if h0.Month != "2026-12" || h0.Provider != "up-a" ||
		math.Abs(h0.ActualCostUsd-1.25) > 1e-9 || math.Abs(h0.EquivalentCostUsd-2.0) > 1e-9 ||
		math.Abs(h0.SavingUsd-0.75) > 1e-9 || h0.Unpriced != (gen.Unpriced{}) {
		t.Errorf("history[0] = %+v", h0)
	}
	if h1.Month != "2026-11" || h1.Provider != "codex" ||
		h1.ActualCostUsd != 0 || math.Abs(h1.EquivalentCostUsd-2.5) > 1e-9 ||
		math.Abs(h1.SavingUsd-2.5) > 1e-9 || h1.Unpriced != (gen.Unpriced{Actual: 0, Equivalent: 1}) {
		t.Errorf("history[1] = %+v", h1)
	}
}

func TestPriceOverridesRoundTrip(t *testing.T) {
	env, _, pricer := newBillingTestEnv(t)

	for _, bad := range []string{"gpt-x1", "/gpt-x1", "openai/", ""} {
		code, body := env.do(t, env.client, http.MethodPut, "/api/price-overrides",
			`{"items":[{"provider":"up-a","model":"m1","price_as":"`+bad+`"}]}`)
		if code != http.StatusBadRequest || errCode(t, body) != "invalid_request" {
			t.Fatalf("bad price_as %q = %d %s", bad, code, body)
		}
		var e gen.Error
		decode(t, body, &e)
		want := `price_as must be "<source>/<model>"; got "` + bad + `"`
		if e.Error.Message != want {
			t.Errorf("message = %q, want %q", e.Error.Message, want)
		}
	}

	beforeRefreshes := pricer.refreshes
	code, body := env.do(t, env.client, http.MethodPut, "/api/price-overrides",
		`{"items":[{"provider":"up-a","model":"m1","price_as":"unknown-source/unknown-model"}]}`)
	if code != http.StatusOK {
		t.Fatalf("PUT /api/price-overrides = %d %s", code, body)
	}
	if pricer.refreshes != beforeRefreshes+1 {
		t.Errorf("Refresh calls = %d, want %d", pricer.refreshes, beforeRefreshes+1)
	}

	code, body = env.do(t, env.client, http.MethodGet, "/api/price-overrides", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/price-overrides = %d %s", code, body)
	}
	var list gen.PriceOverrideList
	decode(t, body, &list)
	if len(list.Items) != 1 || list.Items[0] != (gen.PriceOverride{Provider: "up-a", Model: "m1", PriceAs: "unknown-source/unknown-model"}) {
		t.Errorf("overrides = %+v", list.Items)
	}

	// Replace with empty clears all.
	code, _ = env.do(t, env.client, http.MethodPut, "/api/price-overrides", `{"items":[]}`)
	if code != http.StatusOK {
		t.Fatalf("clear overrides = %d", code)
	}
	_, body = env.do(t, env.client, http.MethodGet, "/api/price-overrides", "")
	decode(t, body, &list)
	if len(list.Items) != 0 {
		t.Errorf("after clear = %+v, want empty", list.Items)
	}
}

func TestBillingAudited(t *testing.T) {
	env, _, _ := newBillingTestEnv(t)

	if code, body := env.do(t, env.client, http.MethodPut, "/api/billing",
		`{"items":[{"provider":"up-a","mode":"free"}]}`); code != http.StatusOK {
		t.Fatalf("PUT /api/billing = %d %s", code, body)
	}
	if code, body := env.do(t, env.client, http.MethodPut, "/api/price-overrides",
		`{"items":[{"provider":"up-a","model":"m1","price_as":"openai/gpt-x1"}]}`); code != http.StatusOK {
		t.Fatalf("PUT /api/price-overrides = %d %s", code, body)
	}

	for _, op := range []string{"setBilling", "setPriceOverrides"} {
		code, body := env.do(t, env.client, http.MethodGet, "/api/audit?operation="+op, "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/audit?operation=%s = %d %s", op, code, body)
		}
		var page gen.AuditList
		decode(t, body, &page)
		if page.Total != 1 || len(page.Items) != 1 || page.Items[0].OperationId != op {
			t.Errorf("audit for %s = %+v", op, page)
		}
	}
}

func TestBillingSurplusProvider(t *testing.T) {
	env, st, _ := newBillingTestEnv(t)
	ctx := t.Context()

	if _, err := env.providers.Create(ctx, Provider{Name: "sp", Kind: "surplus"}); err != nil {
		t.Fatal(err)
	}

	code, body := env.do(t, env.client, http.MethodGet, "/api/billing", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/billing = %d %s", code, body)
	}
	var got gen.BillingList
	decode(t, body, &got)
	var spItem *gen.BillingItem
	for i := range got.Items {
		if got.Items[i].Provider == "sp" {
			spItem = &got.Items[i]
		}
	}
	if spItem == nil || spItem.Mode != gen.BillingModeSurplus || !spItem.Default {
		t.Fatalf("sp default billing = %+v, want mode=surplus default=true", spItem)
	}

	// Switch sp to free, then back to surplus (which drops the stored override).
	code, body = env.do(t, env.client, http.MethodPut, "/api/billing", `{"items":[{"provider":"sp","mode":"free"}]}`)
	if code != http.StatusOK {
		t.Fatalf("PUT free = %d %s", code, body)
	}
	stored, err := st.Billings(ctx)
	if err != nil || len(stored) != 1 || stored[0].Provider != "sp" || stored[0].Mode != "free" {
		t.Fatalf("stored after free = %+v, %v", stored, err)
	}

	code, body = env.do(t, env.client, http.MethodPut, "/api/billing", `{"items":[{"provider":"sp","mode":"surplus"}]}`)
	if code != http.StatusOK {
		t.Fatalf("PUT surplus = %d %s", code, body)
	}
	stored, err = st.Billings(ctx)
	if err != nil || len(stored) != 0 {
		t.Fatalf("stored after reset to surplus = %+v, %v; want empty", stored, err)
	}

	// Non-surplus provider still refuses surplus mode.
	code, body = env.do(t, env.client, http.MethodPut, "/api/billing", `{"items":[{"provider":"up-a","mode":"surplus"}]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("PUT surplus on up-a = %d %s, want 400", code, body)
	}
}
