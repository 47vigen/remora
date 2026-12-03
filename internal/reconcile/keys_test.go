package reconcile

import (
	"reflect"
	"testing"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/store"
)

func TestEngineKeySelection(t *testing.T) {
	cases := []struct {
		strategy alias.Strategy
		want     string
	}{
		{"", ""},
		{alias.StrategyRandom, ""},
		{alias.StrategyPriority, "priority"},
		{alias.StrategyFillFirst, "priority"},
		{alias.StrategyRoundRobin, "round-robin"},
		{alias.StrategyP2C, "p2c"},
		{alias.StrategyLeastUsed, "least-used"},
	}
	for _, tc := range cases {
		if got := EngineKeySelection(tc.strategy); got != tc.want {
			t.Errorf("EngineKeySelection(%q) = %q, want %q", tc.strategy, got, tc.want)
		}
	}
}

func TestKeyWeights(t *testing.T) {
	p0 := 0
	p5 := 5
	keys := []store.ProviderKey{
		{ID: "a", Name: "a", Priority: &p5},
		{ID: "b", Name: "b", Priority: nil},
		{ID: "d", Name: "d", Priority: &p0},
		{ID: "c", Name: "c", Priority: &p0},
	}

	cases := []struct {
		name     string
		strategy alias.Strategy
		want     map[string]float64
	}{
		{
			name:     "priority",
			strategy: alias.StrategyPriority,
			want:     map[string]float64{"a": 6, "b": 1, "c": 1, "d": 1},
		},
		{
			name:     "fill-first",
			strategy: alias.StrategyFillFirst,
			want:     map[string]float64{"a": 4, "c": 3, "d": 2, "b": 1},
		},
		{
			name:     "random",
			strategy: alias.StrategyRandom,
			want:     map[string]float64{"a": 1, "b": 1, "c": 1, "d": 1},
		},
		{
			name:     "p2c",
			strategy: alias.StrategyP2C,
			want:     map[string]float64{"a": 1, "b": 1, "c": 1, "d": 1},
		},
		{
			name:     "round-robin",
			strategy: alias.StrategyRoundRobin,
			want:     map[string]float64{"a": 1, "b": 1, "c": 1, "d": 1},
		},
		{
			name:     "least-used",
			strategy: alias.StrategyLeastUsed,
			want:     map[string]float64{"a": 1, "b": 1, "c": 1, "d": 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := KeyWeights(tc.strategy, keys)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("KeyWeights(%q) = %v, want %v", tc.strategy, got, tc.want)
			}
		})
	}
}
