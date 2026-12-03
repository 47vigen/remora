package costroute

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/stats"
	"github.com/47vigen/remora/internal/surplus"
)

type fakeMarket struct {
	ready  bool
	quotes map[string]surplus.Quote
}

func (f *fakeMarket) Quote(provider, model string) (surplus.Quote, bool) {
	q, ok := f.quotes[provider+"/"+model]
	return q, ok
}

func (f *fakeMarket) Ready() bool { return f.ready }

func pricedQuote(in, out, cache int64, sellers int) surplus.Quote {
	q := surplus.Quote{
		Input:          new(in),
		Output:         new(out),
		HealthySellers: sellers,
	}
	if cache != 0 {
		q.CacheRead = new(cache)
	}
	return q
}

func TestOrderCheapestFirst(t *testing.T) {
	m := &fakeMarket{
		ready: true,
		quotes: map[string]surplus.Quote{
			"sur/a": pricedQuote(300, 1200, 0, 2),
			"sur/b": pricedQuote(100, 400, 0, 3),
		},
	}
	r := New(m, nil, nil)
	a := alias.Alias{Name: "chat", Strategy: alias.StrategyCost}
	ordered, prices := r.Order(a, []string{"sur/a", "sur/b", "direct/c"})

	wantOrder := []string{"sur/b", "sur/a", "direct/c"}
	wantPrices := []int64{175, 525, -1}
	if !slices.Equal(ordered, wantOrder) {
		t.Fatalf("ordered = %v, want %v", ordered, wantOrder)
	}
	if !slices.Equal(prices, wantPrices) {
		t.Fatalf("prices = %v, want %v", prices, wantPrices)
	}

	view := r.Explain(a, []string{"sur/a", "sur/b", "direct/c"}, nil)
	if view.Pick != "sur/b" {
		t.Errorf("Explain.Pick = %q, want sur/b", view.Pick)
	}
	if view.Reason != "Cheapest live member at this alias's token mix." {
		t.Errorf("Explain.Reason = %q", view.Reason)
	}
}

func TestOrderTiesKeepDeclared(t *testing.T) {
	m := &fakeMarket{
		ready: true,
		quotes: map[string]surplus.Quote{
			"sur/a": pricedQuote(200, 600, 0, 1),
			"sur/b": pricedQuote(200, 600, 0, 5),
		},
	}
	r := New(m, nil, nil)
	a := alias.Alias{Name: "tied", Strategy: alias.StrategyCost}
	ordered, prices := r.Order(a, []string{"sur/a", "sur/b"})

	if !slices.Equal(ordered, []string{"sur/a", "sur/b"}) {
		t.Fatalf("ordered = %v, want [sur/a sur/b]", ordered)
	}
	if !slices.Equal(prices, []int64{300, 300}) {
		t.Fatalf("prices = %v, want [300 300]", prices)
	}
}

func TestOrderDropsNoSellers(t *testing.T) {
	m := &fakeMarket{
		ready: true,
		quotes: map[string]surplus.Quote{
			"sur/a": pricedQuote(300, 1200, 0, 2),
			"sur/b": {HealthySellers: 0}, // as parseMarkets returns when 0 trusted healthy sellers
		},
	}
	r := New(m, nil, nil)
	a := alias.Alias{Name: "drop", Strategy: alias.StrategyCost}
	refs := []string{"sur/a", "sur/b", "direct/c"}
	ordered, prices := r.Order(a, refs)

	if !slices.Equal(ordered, []string{"sur/a", "direct/c"}) {
		t.Fatalf("ordered = %v, want [sur/a direct/c]", ordered)
	}
	if !slices.Equal(prices, []int64{525, -1}) {
		t.Fatalf("prices = %v, want [525 -1]", prices)
	}

	view := r.Explain(a, refs, nil)
	if len(view.Members) != 3 {
		t.Fatalf("len(Members) = %d, want 3", len(view.Members))
	}
	if view.Members[0].Ref != "sur/a" || view.Members[0].State != "priced" {
		t.Errorf("Members[0] = %+v, want sur/a priced", view.Members[0])
	}
	if view.Members[1].Ref != "direct/c" || view.Members[1].State != "unpriced" {
		t.Errorf("Members[1] = %+v, want direct/c unpriced", view.Members[1])
	}
	if view.Members[2].Ref != "sur/b" || view.Members[2].State != "no-sellers" {
		t.Errorf("Members[2] = %+v, want sur/b no-sellers", view.Members[2])
	}
	if view.Members[2].EffectiveUSD != nil {
		t.Errorf("no-sellers EffectiveUSD = %v, want nil", *view.Members[2].EffectiveUSD)
	}
}

func TestOrderAllDroppedKeepsDeclared(t *testing.T) {
	m := &fakeMarket{
		ready: true,
		quotes: map[string]surplus.Quote{
			"sur/a": {HealthySellers: 0},
			"sur/b": pricedQuote(100, 400, 0, 0),
		},
	}
	r := New(m, nil, nil)
	a := alias.Alias{Name: "empty", Strategy: alias.StrategyCost}
	refs := []string{"sur/a", "sur/b"}
	ordered, prices := r.Order(a, refs)

	if !slices.Equal(ordered, refs) {
		t.Fatalf("ordered = %v, want %v", ordered, refs)
	}
	if !slices.Equal(prices, []int64{-1, -1}) {
		t.Fatalf("prices = %v, want [-1 -1]", prices)
	}

	view := r.Explain(a, refs, nil)
	if view.Pick != "sur/a" {
		t.Errorf("Explain.Pick = %q, want sur/a", view.Pick)
	}
	if view.Reason != "Every Surplus member has no healthy sellers: declared order." {
		t.Errorf("Explain.Reason = %q", view.Reason)
	}
}

func TestOrderNoSnapshotIsPriority(t *testing.T) {
	m := &fakeMarket{
		ready: false,
		quotes: map[string]surplus.Quote{
			"sur/a": pricedQuote(300, 1200, 0, 2),
			"sur/b": pricedQuote(100, 400, 0, 2),
		},
	}
	r := New(m, nil, nil)
	a := alias.Alias{Name: "cold", Strategy: alias.StrategyCost}
	refs := []string{"sur/a", "sur/b"}
	ordered, prices := r.Order(a, refs)

	if !slices.Equal(ordered, refs) {
		t.Fatalf("ordered = %v, want %v", ordered, refs)
	}
	if !slices.Equal(prices, []int64{-1, -1}) {
		t.Fatalf("prices = %v, want [-1 -1]", prices)
	}

	view := r.Explain(a, refs, nil)
	if view.Pick != "sur/a" {
		t.Errorf("Explain.Pick = %q, want sur/a", view.Pick)
	}
	if view.Reason != "No market prices yet: members are tried in declared order." {
		t.Errorf("Explain.Reason = %q", view.Reason)
	}
}

func TestOrderThinkingSuffix(t *testing.T) {
	m := &fakeMarket{
		ready: true,
		quotes: map[string]surplus.Quote{
			"s/m": pricedQuote(100, 400, 0, 2),
			"s/n": pricedQuote(300, 1200, 0, 2),
		},
	}
	r := New(m, nil, nil)
	a := alias.Alias{Name: "think", Strategy: alias.StrategyCost}
	ordered, prices := r.Order(a, []string{"s/n", "s/m(high)"})

	if !slices.Equal(ordered, []string{"s/m(high)", "s/n"}) {
		t.Fatalf("ordered = %v, want [s/m(high) s/n]", ordered)
	}
	if !slices.Equal(prices, []int64{175, 525}) {
		t.Fatalf("prices = %v, want [175 525]", prices)
	}
}

func TestOrderCacheShareWithoutCachePrice(t *testing.T) {
	m := &fakeMarket{
		ready: true,
		quotes: map[string]surplus.Quote{
			"s/a": {Input: new(int64(100)), Output: new(int64(0)), CacheRead: nil, HealthySellers: 2},
			"s/b": {Input: new(int64(100)), Output: new(int64(0)), CacheRead: new(int64(0)), HealthySellers: 2},
		},
	}
	r := New(m, nil, nil)
	a := alias.Alias{
		Name:     "cached",
		Strategy: alias.StrategyCost,
		CostMix:  &alias.CostMix{In: 0.5, Out: 0, Cache: 0.5},
	}
	ordered, prices := r.Order(a, []string{"s/a", "s/b"})

	if !slices.Equal(ordered, []string{"s/a", "s/b"}) {
		t.Fatalf("ordered = %v, want [s/a s/b]", ordered)
	}
	if !slices.Equal(prices, []int64{100, 100}) {
		t.Fatalf("prices = %v, want [100 100]", prices)
	}
}

func TestMixPinnedLearnedDefault(t *testing.T) {
	m := &fakeMarket{ready: true}
	tokens := func(_ context.Context, _ time.Time) (map[string]stats.Mix, error) {
		return map[string]stats.Mix{
			"r-learned": {Requests: 60, Input: 300, Output: 100, CacheRead: 600},
			"r-low":     {Requests: 49, Input: 300, Output: 100, CacheRead: 600},
		}, nil
	}
	r := New(m, tokens, nil)
	r.SetRuleAliases(map[string]string{
		"r-learned": "learned",
		"r-low":     "low",
	})
	if err := r.RefreshMix(t.Context()); err != nil {
		t.Fatal(err)
	}

	pinned := r.Explain(alias.Alias{
		Name:     "learned",
		Strategy: alias.StrategyCost,
		CostMix:  &alias.CostMix{In: 7, Out: 1, Cache: 2},
	}, nil, nil)
	if pinned.MixSource != "pinned" {
		t.Fatalf("pinned MixSource = %q, want pinned", pinned.MixSource)
	}
	assertMixClose(t, pinned.Mix, alias.CostMix{In: 0.7, Out: 0.1, Cache: 0.2})

	learned := r.Explain(alias.Alias{Name: "learned", Strategy: alias.StrategyCost}, nil, nil)
	if learned.MixSource != "learned" {
		t.Fatalf("learned MixSource = %q, want learned", learned.MixSource)
	}
	assertMixClose(t, learned.Mix, alias.CostMix{In: 0.3, Out: 0.1, Cache: 0.6})

	def := r.Explain(alias.Alias{Name: "low", Strategy: alias.StrategyCost}, nil, nil)
	if def.MixSource != "default" {
		t.Fatalf("default MixSource = %q, want default", def.MixSource)
	}
	assertMixClose(t, def.Mix, alias.CostMix{In: 0.75, Out: 0.25, Cache: 0})
}

func TestRankerMixCountsMemberRules(t *testing.T) {
	m := &fakeMarket{ready: true}
	tokens := func(_ context.Context, _ time.Time) (map[string]stats.Mix, error) {
		return map[string]stats.Mix{
			"r0": {Requests: 20, Input: 200, Output: 100, CacheRead: 200},
			"r1": {Requests: 20, Input: 200, Output: 100, CacheRead: 200},
			"r2": {Requests: 20, Input: 200, Output: 100, CacheRead: 200},
		}, nil
	}
	r := New(m, tokens, nil)

	// Only default rule mapped: 20 requests < 50 -> default.
	r.SetRuleAliases(map[string]string{"r0": "x"})
	if err := r.RefreshMix(t.Context()); err != nil {
		t.Fatal(err)
	}
	v1 := r.Explain(alias.Alias{Name: "x", Strategy: alias.StrategyCost}, nil, nil)
	if v1.MixSource != "default" {
		t.Fatalf("only r0: MixSource = %q, want default", v1.MixSource)
	}

	// Default + member rules mapped: 60 requests >= 50 -> learned.
	r.SetRuleAliases(map[string]string{"r0": "x", "r1": "x", "r2": "x"})
	if err := r.RefreshMix(t.Context()); err != nil {
		t.Fatal(err)
	}
	v2 := r.Explain(alias.Alias{Name: "x", Strategy: alias.StrategyCost}, nil, nil)
	if v2.MixSource != "learned" {
		t.Fatalf("r0+r1+r2: MixSource = %q, want learned", v2.MixSource)
	}
	assertMixClose(t, v2.Mix, alias.CostMix{In: 0.4, Out: 0.2, Cache: 0.4})
}

func TestRankerMixWindow(t *testing.T) {
	fixed := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	var gotSince time.Time
	r := New(&fakeMarket{ready: true}, func(_ context.Context, since time.Time) (map[string]stats.Mix, error) {
		gotSince = since
		return nil, nil
	}, func() time.Time { return fixed })

	if err := r.RefreshMix(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := fixed.Add(-168 * time.Hour)
	if !gotSince.Equal(want) {
		t.Fatalf("since = %v, want %v", gotSince, want)
	}
}

func TestExplainUnpricedIsNil(t *testing.T) {
	disc := 25.0
	m := &fakeMarket{
		ready: true,
		quotes: map[string]surplus.Quote{
			"sur/priced": {
				Input:          new(int64(1_000_000)),
				Output:         new(int64(2_000_000)),
				HealthySellers: 4,
				DiscountPct:    &disc,
				Trend:          &surplus.Trend{Direction: "down"},
			},
			"sur3/zero": {
				Input:          new(int64(0)),
				Output:         new(int64(0)),
				HealthySellers: 2,
			},
			"sur/cool-wide": pricedQuote(100_000, 200_000, 0, 3),
			"sur2/cool-one": pricedQuote(50_000, 100_000, 0, 3),
		},
	}
	r := New(m, nil, nil)
	a := alias.Alias{Name: "mix", Strategy: alias.StrategyCost}
	cooling := map[alias.Target]time.Time{
		{Provider: "sur", Model: alias.AnyModel}: time.Now().Add(time.Minute),
		{Provider: "sur2", Model: "cool-one"}:    time.Now().Add(time.Minute),
	}

	// Only direct/u and sur3/zero are live (sur/* is provider-wide cooling, sur2/cool-one is cooling).
	view := r.Explain(a, []string{"direct/u", "sur3/zero", "sur/cool-wide", "sur2/cool-one"}, cooling)
	if view.Pick != "direct/u" {
		t.Fatalf("Pick = %q, want direct/u", view.Pick)
	}
	if view.Reason != "No priced member is live: the first other member in declared order." {
		t.Errorf("Reason = %q", view.Reason)
	}
	if len(view.Members) != 4 {
		t.Fatalf("len(Members) = %d, want 4", len(view.Members))
	}
	for _, idx := range []int{0, 1} {
		mv := view.Members[idx]
		if mv.State != "unpriced" {
			t.Errorf("Members[%d].State = %q, want unpriced", idx, mv.State)
		}
		if mv.EffectiveUSD != nil || mv.DiscountPct != nil || mv.Trend != nil || mv.HealthySellers != nil {
			t.Errorf("unpriced member %+v has non-nil optional field", mv)
		}
	}
	for _, idx := range []int{2, 3} {
		if view.Members[idx].State != "cooling" {
			t.Errorf("Members[%d].State = %q, want cooling", idx, view.Members[idx].State)
		}
	}

	// Also verify priced member fields when not cooling.
	viewPriced := r.Explain(a, []string{"direct/u", "sur/priced"}, nil)
	if viewPriced.Members[0].Ref != "sur/priced" || viewPriced.Members[0].State != "priced" {
		t.Fatalf("Members[0] = %+v, want sur/priced priced", viewPriced.Members[0])
	}
	if viewPriced.Members[0].EffectiveUSD == nil || math.Abs(*viewPriced.Members[0].EffectiveUSD-1.25) > 1e-9 {
		t.Errorf("EffectiveUSD = %v, want 1.25", viewPriced.Members[0].EffectiveUSD)
	}
	if viewPriced.Members[0].DiscountPct == nil || *viewPriced.Members[0].DiscountPct != 25.0 {
		t.Errorf("DiscountPct = %v, want 25.0", viewPriced.Members[0].DiscountPct)
	}
	if viewPriced.Members[0].Trend == nil || *viewPriced.Members[0].Trend != "down" {
		t.Errorf("Trend = %v, want down", viewPriced.Members[0].Trend)
	}
	if viewPriced.Members[0].HealthySellers == nil || *viewPriced.Members[0].HealthySellers != 4 {
		t.Errorf("HealthySellers = %v, want 4", viewPriced.Members[0].HealthySellers)
	}
}

func TestRankerRetainsRuleAttributionDuringLearningWindow(t *testing.T) {
	cur := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	tokens := func(_ context.Context, _ time.Time) (map[string]stats.Mix, error) {
		return map[string]stats.Mix{
			"rule-member-1": {Requests: 200, Input: 1000, Output: 1000, CacheRead: 0},
		}, nil
	}
	r := New(&fakeMarket{ready: true}, tokens, func() time.Time { return cur })
	r.SetRuleAliases(map[string]string{"rule-default": "cheap", "rule-member-1": "cheap"})
	// Member rule temporarily disappears (e.g. second member cooled down).
	cur = cur.Add(time.Hour)
	r.SetRuleAliases(map[string]string{"rule-default": "cheap"})
	if err := r.RefreshMix(context.Background()); err != nil {
		t.Fatalf("RefreshMix: %v", err)
	}
	view := r.Explain(alias.Alias{Name: "cheap", Strategy: alias.StrategyCost}, []string{"sur/a"}, nil)
	if view.MixSource != "learned" {
		t.Fatalf("MixSource = %q, want learned (historical rule attribution preserved)", view.MixSource)
	}
	assertMixClose(t, view.Mix, alias.CostMix{In: 0.5, Out: 0.5, Cache: 0})

	// Once older than the 7-day learning window, stale rule IDs are pruned.
	cur = cur.Add(mixWindow + time.Minute)
	r.SetRuleAliases(map[string]string{"rule-default": "cheap"})
	if err := r.RefreshMix(context.Background()); err != nil {
		t.Fatalf("RefreshMix after window: %v", err)
	}
	view = r.Explain(alias.Alias{Name: "cheap", Strategy: alias.StrategyCost}, []string{"sur/a"}, nil)
	if view.MixSource != "default" {
		t.Fatalf("MixSource after window = %q, want default", view.MixSource)
	}
}

func assertMixClose(t *testing.T, got, want alias.CostMix) {
	t.Helper()
	if math.Abs(got.In-want.In) > 1e-9 || math.Abs(got.Out-want.Out) > 1e-9 || math.Abs(got.Cache-want.Cache) > 1e-9 {
		t.Errorf("mix = %+v, want %+v", got, want)
	}
}

func BenchmarkOrder(b *testing.B) {
	m := &fakeMarket{
		ready: true,
		quotes: map[string]surplus.Quote{
			"sur/m1": pricedQuote(500_000, 1_500_000, 100_000, 4),
			"sur/m2": pricedQuote(200_000, 800_000, 50_000, 2),
			"sur/m3": pricedQuote(300_000, 900_000, 0, 5),
			"sur/m4": pricedQuote(150_000, 600_000, 40_000, 1),
			"sur/m5": pricedQuote(400_000, 1_200_000, 80_000, 3),
			"sur/m6": {HealthySellers: 0},
		},
	}
	r := New(m, nil, nil)
	a := alias.Alias{Name: "bench", Strategy: alias.StrategyCost}
	refs := []string{"sur/m1", "sur/m2", "sur/m3", "sur/m4", "sur/m5", "sur/m6", "direct/m7", "direct/m8"}
	b.ReportAllocs()
	for b.Loop() {
		ordered, prices := r.Order(a, refs)
		if len(ordered) != 7 || len(prices) != 7 {
			b.Fatalf("unexpected len %d %d", len(ordered), len(prices))
		}
	}
}
