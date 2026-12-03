package cost_test

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/cost"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/prices"
	"github.com/47vigen/remora/internal/store"
)

type fakeSource struct {
	fn func(row bifrost.Log) (float64, bool)
}

func (f fakeSource) Actual(row bifrost.Log) (float64, bool) {
	return f.fn(row)
}

type fakeEquivSource struct {
	fn func(provider, model string) (prices.Price, bool)
}

func (f fakeEquivSource) Equivalent(provider, model string) (prices.Price, bool) {
	return f.fn(provider, model)
}

func assertNear(t *testing.T, label string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil, want %.8f", label, want)
	}
	if math.Abs(*got-want) > 1e-12 {
		t.Fatalf("%s: got %.12f, want %.12f", label, *got, want)
	}
}

func makeCatalog(entries ...store.CatalogEntry) func() *prices.Catalog {
	cat := prices.NewCatalog(entries)
	return func() *prices.Catalog { return cat }
}

func TestDefaultModes(t *testing.T) {
	p := cost.New(cost.Deps{
		Providers: func(context.Context) ([]store.Provider, error) {
			return []store.Provider{
				{Name: "up-a", Kind: store.KindOpenAICompatible},
				{Name: "up-free", Kind: store.KindOpenAICompatible},
				{Name: "surp", Kind: store.ProviderKind("surplus")},
			}, nil
		},
		Billings: func(context.Context) ([]store.Billing, error) {
			return []store.Billing{
				{Provider: "up-free", Mode: string(cost.ModeFree)},
				{Provider: "codex", Mode: string(cost.ModeSubscription), MonthlyFeeUSD: new(20.0)},
			}, nil
		},
		Overrides: func(context.Context) ([]store.PriceOverride, error) { return nil, nil },
		Catalog:   makeCatalog(),
	})
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	if mode, fee := p.Mode("claude"); mode != cost.ModeSubscription || fee != nil {
		t.Fatalf("claude: got (%q, %v), want (subscription, nil)", mode, fee)
	}
	if mode, fee := p.Mode("codex"); mode != cost.ModeSubscription || fee == nil || *fee != 20.0 {
		t.Fatalf("codex: got (%q, %v), want (subscription, 20)", mode, fee)
	}
	if mode, fee := p.Mode("up-a"); mode != cost.ModeMetered || fee != nil {
		t.Fatalf("up-a: got (%q, %v), want (metered, nil)", mode, fee)
	}
	if mode, fee := p.Mode("up-free"); mode != cost.ModeFree || fee != nil {
		t.Fatalf("up-free: got (%q, %v), want (free, nil)", mode, fee)
	}
	if mode, fee := p.Mode("surp"); mode != cost.ModeSurplus || fee != nil {
		t.Fatalf("surp: got (%q, %v), want (surplus, nil)", mode, fee)
	}
}

func TestActualStates(t *testing.T) {
	cat := makeCatalog(
		store.CatalogEntry{Source: "openai", Model: "gpt-x1", Input: 2, Output: 8, CacheRead: new(0.5), CacheWrite: new(2.5)},
		store.CatalogEntry{Source: "openrouter", Model: "gpt-x1", Input: 2, Output: 8, CacheRead: new(0.5), CacheWrite: new(2.5)},
	)
	p := cost.New(cost.Deps{
		Providers: func(context.Context) ([]store.Provider, error) {
			return []store.Provider{
				{Name: "up-a", Kind: store.KindOpenAICompatible},
				{Name: "ts-or", Kind: store.KindTypeSafeCompatible},
				{Name: "or", Kind: store.KindBuiltin, Type: "openrouter"},
				{Name: "up-free", Kind: store.KindOpenAICompatible},
			}, nil
		},
		Billings: func(context.Context) ([]store.Billing, error) {
			return []store.Billing{
				{Provider: "up-free", Mode: string(cost.ModeFree)},
			}, nil
		},
		Overrides: func(context.Context) ([]store.PriceOverride, error) { return nil, nil },
		Catalog:   cat,
	})
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	// Expected catalogue cost for 1000 prompt + 100 completion on gpt-x1: (1000*2 + 100*8)/1e6 = 0.0028
	wantCat := 0.0028

	tests := []struct {
		name      string
		row       bifrost.Log
		wantAct   *float64
		wantState cost.State
		wantEq    *float64
		wantEqSt  cost.State
	}{
		{
			name: "custom upstream charge exact",
			row: bifrost.Log{
				ID: "1", Timestamp: now, Provider: "up-a", Model: "gpt-x1", Status: "success",
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100,
					Cost: &bifrost.TokenCost{TotalCost: 0.02, ProviderReported: true},
				},
			},
			wantAct: new(0.02), wantState: cost.StateExact,
			wantEq: new(wantCat), wantEqSt: cost.StateExact,
		},
		{
			name: "typesafe-compatible upstream charge exact with unpriced equivalent",
			row: bifrost.Log{
				ID: "1b", Timestamp: now, Provider: "ts-or", Model: "perplexity/pplx-decider-v1", Status: "success",
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 500, CompletionTokens: 0, TotalTokens: 500,
					Cost: &bifrost.TokenCost{TotalCost: 0.00042, ProviderReported: true},
				},
			},
			wantAct: new(0.00042), wantState: cost.StateExact,
			wantEq: nil, wantEqSt: cost.StateUnpriced,
		},
		{
			name: "typesafe-compatible free model with usage.cost 0 is exact zero not unpriced",
			row: bifrost.Log{
				ID: "1c", Timestamp: now, Provider: "ts-or", Model: "perplexity/pplx-decider:free", Status: "success",
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 500, CompletionTokens: 0, TotalTokens: 500,
					Cost: &bifrost.TokenCost{TotalCost: 0, ProviderReported: true},
				},
			},
			wantAct: new(0.0), wantState: cost.StateExact,
			wantEq: nil, wantEqSt: cost.StateUnpriced,
		},
		{
			name: "builtin openrouter upstream charge exact",
			row: bifrost.Log{
				ID: "2", Timestamp: now, Provider: "or", Model: "gpt-x1", Status: "success",
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100,
					Cost: &bifrost.TokenCost{TotalCost: 0.02},
				},
			},
			wantAct: new(0.02), wantState: cost.StateExact,
			wantEq: new(wantCat), wantEqSt: cost.StateExact,
		},
		{
			name: "engine breakdown uses catalogue price estimated not engine total",
			row: bifrost.Log{
				ID: "3", Timestamp: now, Provider: "up-a", Model: "gpt-x1", Status: "success",
				Cost: new(0.02),
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100,
					Cost: &bifrost.TokenCost{InputCost: 0.015, OutputCost: 0.005, TotalCost: 0.02},
				},
			},
			wantAct: new(wantCat), wantState: cost.StateEstimated,
			wantEq: new(wantCat), wantEqSt: cost.StateExact,
		},
		{
			name: "upstream cost 0 with engine breakdown is estimated never exact",
			row: bifrost.Log{
				ID: "4", Timestamp: now, Provider: "up-a", Model: "unknown-model", Status: "success",
				Cost: new(0.015),
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100,
					Cost: &bifrost.TokenCost{InputCost: 0.01, OutputCost: 0.005, TotalCost: 0},
				},
			},
			wantAct: new(0.015), wantState: cost.StateEstimated,
			wantEq: nil, wantEqSt: cost.StateUnpriced,
		},
		{
			name: "no cost and no price is unpriced",
			row: bifrost.Log{
				ID: "5", Timestamp: now, Provider: "up-a", Model: "unknown-model", Status: "success",
				TokenUsage: &bifrost.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100},
			},
			wantAct: nil, wantState: cost.StateUnpriced,
			wantEq: nil, wantEqSt: cost.StateUnpriced,
		},
		{
			name: "nan inf negative engine costs ignored",
			row: bifrost.Log{
				ID: "6", Timestamp: now, Provider: "up-a", Model: "unknown-model", Status: "success",
				Cost:       new(math.NaN()),
				TokenUsage: &bifrost.TokenUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
			},
			wantAct: nil, wantState: cost.StateUnpriced,
			wantEq: nil, wantEqSt: cost.StateUnpriced,
		},
		{
			name: "negative engine cost ignored",
			row: bifrost.Log{
				ID: "7", Timestamp: now, Provider: "up-a", Model: "unknown-model", Status: "success",
				Cost:       new(-0.5),
				TokenUsage: &bifrost.TokenUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
			},
			wantAct: nil, wantState: cost.StateUnpriced,
			wantEq: nil, wantEqSt: cost.StateUnpriced,
		},
		{
			name: "inf engine cost ignored",
			row: bifrost.Log{
				ID: "8", Timestamp: now, Provider: "up-a", Model: "unknown-model", Status: "success",
				Cost:       new(math.Inf(1)),
				TokenUsage: &bifrost.TokenUsage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150},
			},
			wantAct: nil, wantState: cost.StateUnpriced,
			wantEq: nil, wantEqSt: cost.StateUnpriced,
		},
		{
			name: "free provider actual is 0 exact",
			row: bifrost.Log{
				ID: "9", Timestamp: now, Provider: "up-free", Model: "gpt-x1", Status: "success",
				TokenUsage: &bifrost.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100},
			},
			wantAct: new(0.0), wantState: cost.StateExact,
			wantEq: new(wantCat), wantEqSt: cost.StateExact,
		},
		{
			name: "subscription oauth provider actual is 0 exact and public names translated",
			row: bifrost.Log{
				ID: "10", Timestamp: now, Provider: bifrost.OAuthProvider, Model: "codex/gpt-x1", Status: "success",
				TokenUsage: &bifrost.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100},
			},
			wantAct: new(0.0), wantState: cost.StateExact,
			wantEq: new(wantCat), wantEqSt: cost.StateExact,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := p.Price(tc.row)
			if got.ActualState != string(tc.wantState) {
				t.Fatalf("ActualState: got %q, want %q", got.ActualState, tc.wantState)
			}
			if tc.wantAct == nil {
				if got.ActualUSD != nil {
					t.Fatalf("ActualUSD: got %v, want nil", *got.ActualUSD)
				}
			} else {
				assertNear(t, "ActualUSD", got.ActualUSD, *tc.wantAct)
			}
			if got.EquivalentState != string(tc.wantEqSt) {
				t.Fatalf("EquivalentState: got %q, want %q", got.EquivalentState, tc.wantEqSt)
			}
			if tc.wantEq == nil {
				if got.EquivalentUSD != nil {
					t.Fatalf("EquivalentUSD: got %v, want nil", *got.EquivalentUSD)
				}
			} else {
				assertNear(t, "EquivalentUSD", got.EquivalentUSD, *tc.wantEq)
			}
		})
	}
}

func TestEquivalentSplitsCacheTokens(t *testing.T) {
	p := cost.New(cost.Deps{
		Catalog: makeCatalog(store.CatalogEntry{
			Source:     "anthropic",
			Model:      "claude-x",
			Input:      3,
			Output:     15,
			CacheRead:  new(0.3),
			CacheWrite: new(3.75),
		}),
	})
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	row := bifrost.Log{
		ID:        "c1",
		Timestamp: now,
		Provider:  "up-a",
		Model:     "claude-x",
		Status:    "success",
		TokenUsage: &bifrost.TokenUsage{
			PromptTokens:     1200,
			CompletionTokens: 300,
			TotalTokens:      1500,
			PromptTokensDetails: &struct {
				CachedReadTokens  int64 `json:"cached_read_tokens"`
				CachedWriteTokens int64 `json:"cached_write_tokens"`
			}{
				CachedReadTokens:  1024,
				CachedWriteTokens: 64,
			},
		},
	}

	// uncached input = 1200 - 1024 - 64 = 112
	// (112*3 + 300*15 + 1024*0.3 + 64*3.75) / 1e6 = 5383.2 / 1e6 = 0.0053832
	want := (112.0*3 + 300.0*15 + 1024.0*0.3 + 64.0*3.75) / 1e6
	got := p.Price(row)
	assertNear(t, "EquivalentUSD", got.EquivalentUSD, want)
	if got.EquivalentState != string(cost.StateExact) {
		t.Fatalf("EquivalentState: got %q, want exact", got.EquivalentState)
	}

	// Cache tokens exceeding prompt tokens floor uncached input at 0.
	row.TokenUsage.PromptTokens = 500
	wantFloor := (0.0*3 + 300.0*15 + 1024.0*0.3 + 64.0*3.75) / 1e6
	gotFloor := p.Price(row)
	assertNear(t, "EquivalentUSD floored", gotFloor.EquivalentUSD, wantFloor)
}

func TestEquivalentOverride(t *testing.T) {
	p := cost.New(cost.Deps{
		Overrides: func(context.Context) ([]store.PriceOverride, error) {
			return []store.PriceOverride{
				{Provider: "up-a", Model: "m1", PriceAs: "openai/gpt-x1"},
				{Provider: "up-a", Model: "gpt-x1", PriceAs: "openai/does-not-exist"},
				{Provider: "up-a", Model: "bad-fmt", PriceAs: "not-a-ref"},
			}, nil
		},
		Catalog: makeCatalog(store.CatalogEntry{
			Source: "openai",
			Model:  "gpt-x1",
			Input:  2,
			Output: 8,
		}),
	})
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	price, ok := p.Equivalent("up-a", "m1")
	if !ok || price.Input != 2 || price.Output != 8 {
		t.Fatalf("override m1: got (%+v, %v), want ({2 8 ...}, true)", price, ok)
	}

	// Override pointing at an unknown catalogue entry must be unpriced, not fall through to Find("gpt-x1").
	if _, ok := p.Equivalent("up-a", "gpt-x1"); ok {
		t.Fatal("unknown override ref fell through to Find; want false")
	}

	if _, ok := p.Equivalent("up-a", "bad-fmt"); ok {
		t.Fatal("malformed override ref returned ok; want false")
	}
}

func TestEquivalentBuiltinTypeFirst(t *testing.T) {
	p := cost.New(cost.Deps{
		Providers: func(context.Context) ([]store.Provider, error) {
			return []store.Provider{
				{Name: "my-or", Kind: store.KindBuiltin, Type: "openrouter"},
				{Name: "custom", Kind: store.KindOpenAICompatible},
			}, nil
		},
		Catalog: makeCatalog(
			store.CatalogEntry{Source: "openai", Model: "gpt-x1", Input: 2, Output: 8},
			store.CatalogEntry{Source: "openrouter", Model: "gpt-x1", Input: 5, Output: 20},
			store.CatalogEntry{Source: "anthropic", Model: "claude-only", Input: 3, Output: 15},
		),
	})
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	// Builtin openrouter checks TypeSources["openrouter"] first.
	orPrice, ok := p.Equivalent("my-or", "gpt-x1")
	if !ok || orPrice.Input != 5 || orPrice.Output != 20 {
		t.Fatalf("builtin openrouter: got (%+v, %v), want openrouter price {5 20}", orPrice, ok)
	}

	// Custom provider skips TypeSources and uses Find (maker order).
	customPrice, ok := p.Equivalent("custom", "gpt-x1")
	if !ok || customPrice.Input != 2 || customPrice.Output != 8 {
		t.Fatalf("custom provider: got (%+v, %v), want maker price {2 8}", customPrice, ok)
	}

	// Builtin provider whose type source lacks the model falls through to Find.
	fallbackPrice, ok := p.Equivalent("my-or", "claude-only")
	if !ok || fallbackPrice.Input != 3 || fallbackPrice.Output != 15 {
		t.Fatalf("builtin fallthrough: got (%+v, %v), want {3 15}", fallbackPrice, ok)
	}
}

func TestSourceHook(t *testing.T) {
	p := cost.New(cost.Deps{
		Billings: func(context.Context) ([]store.Billing, error) {
			return []store.Billing{
				{Provider: "up-surplus", Mode: string(cost.ModeSurplus)},
			}, nil
		},
		Catalog: makeCatalog(store.CatalogEntry{
			Source: "openai", Model: "gpt-x1", Input: 2, Output: 8,
		}),
	})
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	p.SetSource(cost.ModeSurplus, fakeSource{
		fn: func(row bifrost.Log) (float64, bool) {
			if row.ID == "known" {
				return 0.0012, true
			}
			return 0, false
		},
	})

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	usage := &bifrost.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}

	gotKnown := p.Price(bifrost.Log{
		ID: "known", Timestamp: now, Provider: "up-surplus", Model: "gpt-x1", Status: "success",
		Cost: new(0.99), TokenUsage: usage,
	})
	assertNear(t, "known ActualUSD", gotKnown.ActualUSD, 0.0012)
	if gotKnown.ActualState != string(cost.StateExact) {
		t.Fatalf("known ActualState: got %q, want exact", gotKnown.ActualState)
	}
	assertNear(t, "known EquivalentUSD", gotKnown.EquivalentUSD, 0.0028)

	// ok=false must stay unpriced; surplus never falls back to catalogue or row.Cost.
	gotUnknown := p.Price(bifrost.Log{
		ID: "unknown", Timestamp: now, Provider: "up-surplus", Model: "gpt-x1", Status: "success",
		Cost: new(0.99), TokenUsage: usage,
	})
	if gotUnknown.ActualUSD != nil || gotUnknown.ActualState != string(cost.StateUnpriced) {
		t.Fatalf("unknown actual: got (%v, %q), want (nil, unpriced)", gotUnknown.ActualUSD, gotUnknown.ActualState)
	}
	assertNear(t, "unknown EquivalentUSD", gotUnknown.EquivalentUSD, 0.0028)

	// Concurrent SetSource + Refresh + Price must remain race-free.
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 50 {
			_ = p.Price(bifrost.Log{ID: "known", Timestamp: now, Provider: "up-surplus", Model: "gpt-x1", Status: "success", TokenUsage: usage})
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			_ = p.Refresh(context.Background())
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			p.SetSource(cost.ModeSurplus, fakeSource{fn: func(bifrost.Log) (float64, bool) { return 0.001, true }})
		}
	}()
	wg.Wait()
}

func TestBackfillEstimated(t *testing.T) {
	since := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	p := cost.New(cost.Deps{
		Catalog: makeCatalog(store.CatalogEntry{
			Source: "openai", Model: "gpt-x1", Input: 2, Output: 8,
		}),
		Since: since,
	})

	// Row before Since with exact actual (upstream charge) and exact equivalent -> both downgraded to estimated.
	old := bifrost.Log{
		ID: "old-1", Timestamp: since.Add(-time.Second), Provider: "up-a", Model: "gpt-x1", Status: "success",
		TokenUsage: &bifrost.TokenUsage{
			PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100,
			Cost: &bifrost.TokenCost{TotalCost: 0.01},
		},
	}
	gotOld := p.Price(old)
	if gotOld.ActualState != string(cost.StateEstimated) || gotOld.EquivalentState != string(cost.StateEstimated) {
		t.Fatalf("old priced: got (%q, %q), want (estimated, estimated)", gotOld.ActualState, gotOld.EquivalentState)
	}

	// Row before Since that is unpriced stays unpriced.
	oldUnpriced := bifrost.Log{
		ID: "old-2", Timestamp: since.Add(-time.Second), Provider: "up-a", Model: "unknown", Status: "success",
		TokenUsage: &bifrost.TokenUsage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110},
	}
	gotOldUnpriced := p.Price(oldUnpriced)
	if gotOldUnpriced.ActualState != string(cost.StateUnpriced) || gotOldUnpriced.EquivalentState != string(cost.StateUnpriced) {
		t.Fatalf("old unpriced: got (%q, %q), want (unpriced, unpriced)", gotOldUnpriced.ActualState, gotOldUnpriced.EquivalentState)
	}

	// Row at Since keeps exact.
	fresh := old
	fresh.ID = "fresh-1"
	fresh.Timestamp = since
	gotFresh := p.Price(fresh)
	if gotFresh.ActualState != string(cost.StateExact) || gotFresh.EquivalentState != string(cost.StateExact) {
		t.Fatalf("fresh priced: got (%q, %q), want (exact, exact)", gotFresh.ActualState, gotFresh.EquivalentState)
	}
}

func TestSourceExplicitZero(t *testing.T) {
	p := cost.New(cost.Deps{
		Providers: func(context.Context) ([]store.Provider, error) {
			return []store.Provider{{Name: "sp", Kind: store.KindSurplus}}, nil
		},
		Catalog: makeCatalog(store.CatalogEntry{
			Source: "openai", Model: "gpt-x1", Input: 2, Output: 8,
		}),
	})
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	p.SetSource(cost.ModeSurplus, fakeSource{
		fn: func(row bifrost.Log) (float64, bool) {
			if row.ID == "zero" {
				return 0, true
			}
			return 0, false
		},
	})

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	usage := &bifrost.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}

	gotZero := p.Price(bifrost.Log{
		ID: "zero", Timestamp: now, Provider: "sp", Model: "gpt-x1", Status: "success",
		Cost: new(0.5), TokenUsage: usage,
	})
	assertNear(t, "zero ActualUSD", gotZero.ActualUSD, 0)
	if gotZero.ActualState != string(cost.StateExact) {
		t.Fatalf("zero ActualState: got %q, want exact", gotZero.ActualState)
	}
	assertNear(t, "zero EquivalentUSD", gotZero.EquivalentUSD, 0.0028)

	gotMissing := p.Price(bifrost.Log{
		ID: "missing", Timestamp: now, Provider: "sp", Model: "gpt-x1", Status: "success",
		Cost: new(0.5), TokenUsage: usage,
	})
	if gotMissing.ActualUSD != nil || gotMissing.ActualState != string(cost.StateUnpriced) {
		t.Fatalf("missing actual: got (%v, %q), want (nil, unpriced)", gotMissing.ActualUSD, gotMissing.ActualState)
	}
	assertNear(t, "missing EquivalentUSD", gotMissing.EquivalentUSD, 0.0028)
}

func TestEquivalentSourceHook(t *testing.T) {
	p := cost.New(cost.Deps{
		Providers: func(context.Context) ([]store.Provider, error) {
			return []store.Provider{
				{Name: "sp", Kind: store.KindSurplus},
				{Name: "up-a", Kind: store.KindOpenAICompatible},
			}, nil
		},
		Overrides: func(context.Context) ([]store.PriceOverride, error) {
			return []store.PriceOverride{
				{Provider: "sp", Model: "overridden", PriceAs: "openai/gpt-x1"},
			}, nil
		},
		Catalog: makeCatalog(
			store.CatalogEntry{Source: "openai", Model: "gpt-x1", Input: 2, Output: 8},
			store.CatalogEntry{Source: "anthropic", Model: "claude-x", Input: 3, Output: 15},
		),
	})
	if err := p.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	p.SetEquivalentSource(cost.ModeSurplus, fakeEquivSource{
		fn: func(_, model string) (prices.Price, bool) {
			switch model {
			case "claude-x":
				return prices.Price{Input: 4, Output: 20, CacheRead: 0.4, CacheWrite: 5}, true
			case "overridden":
				return prices.Price{Input: 99, Output: 99}, true
			case "surplus-only":
				return prices.Price{Input: 1, Output: 5, CacheRead: 1, CacheWrite: 1}, true
			default:
				return prices.Price{}, false
			}
		},
	})

	// Explicit price_as override takes precedence over EquivalentSource.
	ov, ok := p.Equivalent("sp", "overridden")
	if !ok || ov.Input != 2 || ov.Output != 8 {
		t.Fatalf("override: got (%+v, %v), want {2 8}", ov, ok)
	}

	// Registered EquivalentSource takes precedence over catalogue for its mode.
	eq, ok := p.Equivalent("sp", "claude-x")
	if !ok || eq.Input != 4 || eq.Output != 20 || eq.CacheRead != 0.4 || eq.CacheWrite != 5 {
		t.Fatalf("surplus equiv: got (%+v, %v), want {4 20 0.4 5}", eq, ok)
	}

	// Non-surplus provider does not use ModeSurplus EquivalentSource.
	other, ok := p.Equivalent("up-a", "claude-x")
	if !ok || other.Input != 3 || other.Output != 15 {
		t.Fatalf("other provider: got (%+v, %v), want {3 15}", other, ok)
	}

	// ok=false from EquivalentSource falls back to catalogue.
	fb, ok := p.Equivalent("sp", "gpt-x1")
	if !ok || fb.Input != 2 || fb.Output != 8 {
		t.Fatalf("fallback to catalogue: got (%+v, %v), want {2 8}", fb, ok)
	}

	// Model only in EquivalentSource is priced even when absent from catalogue.
	only, ok := p.Equivalent("sp", "surplus-only")
	if !ok || only.Input != 1 || only.Output != 5 {
		t.Fatalf("surplus-only: got (%+v, %v), want {1 5}", only, ok)
	}

	// Clearing with nil restores catalogue lookup.
	p.SetEquivalentSource(cost.ModeSurplus, nil)
	cleared, ok := p.Equivalent("sp", "claude-x")
	if !ok || cleared.Input != 3 || cleared.Output != 15 {
		t.Fatalf("after clear: got (%+v, %v), want {3 15}", cleared, ok)
	}

	// Works when Catalog is nil.
	pNoCat := cost.New(cost.Deps{
		Providers: func(context.Context) ([]store.Provider, error) {
			return []store.Provider{{Name: "sp", Kind: store.KindSurplus}}, nil
		},
	})
	if err := pNoCat.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh no-cat: %v", err)
	}
	pNoCat.SetEquivalentSource(cost.ModeSurplus, fakeEquivSource{
		fn: func(_, model string) (prices.Price, bool) {
			if model == "m1" {
				return prices.Price{Input: 1, Output: 2}, true
			}
			return prices.Price{}, false
		},
	})
	nc, ok := pNoCat.Equivalent("sp", "m1")
	if !ok || nc.Input != 1 || nc.Output != 2 {
		t.Fatalf("nil catalog equiv: got (%+v, %v), want {1 2}", nc, ok)
	}
}

func TestErrorRowWithoutTokens(t *testing.T) {
	p := cost.New(cost.Deps{
		Catalog: makeCatalog(store.CatalogEntry{Source: "openai", Model: "gpt-x1", Input: 2, Output: 8}),
	})
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	for _, status := range []string{"error", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			got := p.Price(bifrost.Log{
				ID: "err-" + status, Timestamp: now, Provider: "up-a", Model: "unknown",
				SelectedKeyID: "k1", Status: status, TokenUsage: nil,
			})
			assertNear(t, "ActualUSD", got.ActualUSD, 0)
			assertNear(t, "EquivalentUSD", got.EquivalentUSD, 0)
			if got.ActualState != string(cost.StateExact) || got.EquivalentState != string(cost.StateExact) {
				t.Fatalf("states: got (%q, %q), want (exact, exact)", got.ActualState, got.EquivalentState)
			}
			if got.KeyID != "k1" || got.Provider != "up-a" || got.Model != "unknown" {
				t.Fatalf("identity: got (%q, %q, %q)", got.Provider, got.Model, got.KeyID)
			}
		})
	}
}
