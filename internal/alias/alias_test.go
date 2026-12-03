package alias

import (
	"math"
	"slices"
	"testing"
)

func TestStrategyNames(t *testing.T) {
	for _, s := range Strategies {
		if !s.Valid() {
			t.Errorf("%q.Valid() = false", s)
		}
		if !s.ValidForAlias() {
			t.Errorf("%q.ValidForAlias() = false", s)
		}
	}
	if len(Strategies) != 6 {
		t.Errorf("len(Strategies) = %d, want 6", len(Strategies))
	}
	if StrategyCost.Valid() {
		t.Errorf("%q.Valid() = true, want false", StrategyCost)
	}
	if !StrategyCost.ValidForAlias() {
		t.Errorf("%q.ValidForAlias() = false, want true", StrategyCost)
	}
	wantAlias := append(slices.Clone(Strategies), StrategyCost)
	if !slices.Equal(AliasStrategies, wantAlias) {
		t.Errorf("AliasStrategies = %v, want %v", AliasStrategies, wantAlias)
	}
	for _, s := range []Strategy{"", "fallback", "Round-Robin"} {
		if s.Valid() {
			t.Errorf("%q.Valid() = true", s)
		}
		if s.ValidForAlias() {
			t.Errorf("%q.ValidForAlias() = true", s)
		}
	}
	spreads := map[Strategy]bool{StrategyRoundRobin: true, StrategyRandom: true, StrategyP2C: true, StrategyLeastUsed: true}
	for _, s := range AliasStrategies {
		if s.Spreads() != spreads[s] {
			t.Errorf("%q.Spreads() = %v, want %v", s, s.Spreads(), spreads[s])
		}
		wantRules := spreads[s] || s == StrategyCost
		if s.MemberRules() != wantRules {
			t.Errorf("%q.MemberRules() = %v, want %v", s, s.MemberRules(), wantRules)
		}
	}
}

func TestCostMixValid(t *testing.T) {
	for _, ok := range []CostMix{{In: 0.7, Out: 0.1, Cache: 0.2}, {In: 1}, {Cache: 0.5}} {
		if !ok.Valid() {
			t.Errorf("%+v.Valid() = false, want true", ok)
		}
	}
	for _, bad := range []CostMix{
		{},
		{In: -1, Out: 1},
		{Out: -0.01, Cache: 1},
		{In: 1, Cache: -1},
		{In: math.NaN(), Out: 1},
		{In: math.Inf(1), Out: 1},
		{In: math.MaxFloat64, Out: math.MaxFloat64},
	} {
		if bad.Valid() {
			t.Errorf("%+v.Valid() = true, want false", bad)
		}
	}
}
