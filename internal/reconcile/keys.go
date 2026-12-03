package reconcile

import (
	"cmp"
	"slices"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/store"
)

// EngineKeySelection compiles a remora key strategy into the front door's network_config.key_selection.
// Random (and empty) maps to "" so default providers keep the engine's existing path unchanged.
func EngineKeySelection(st alias.Strategy) string {
	switch st {
	case alias.StrategyPriority, alias.StrategyFillFirst:
		return "priority"
	case alias.StrategyRoundRobin, alias.StrategyP2C, alias.StrategyLeastUsed:
		return string(st)
	default:
		return ""
	}
}

// KeyWeights returns the engine weight (>= 1) for each key of one provider under st.
// For priority, weight is priority+1 (nil -> 1). For fill-first, keys get distinct weights n..1
// ordered by priority desc (nil last), then name asc. All other strategies assign 1 to every key.
func KeyWeights(st alias.Strategy, keys []store.ProviderKey) map[string]float64 {
	weights := make(map[string]float64, len(keys))
	switch st {
	case alias.StrategyPriority:
		for _, k := range keys {
			w := 1.0
			if k.Priority != nil {
				w = float64(max(0, *k.Priority) + 1)
			}
			weights[k.ID] = w
		}
	case alias.StrategyFillFirst:
		ordered := slices.Clone(keys)
		slices.SortFunc(ordered, func(a, b store.ProviderKey) int {
			switch {
			case a.Priority == nil && b.Priority != nil:
				return 1
			case a.Priority != nil && b.Priority == nil:
				return -1
			case a.Priority != nil && b.Priority != nil:
				if c := cmp.Compare(*b.Priority, *a.Priority); c != 0 {
					return c
				}
			}
			if c := cmp.Compare(a.Name, b.Name); c != 0 {
				return c
			}
			return cmp.Compare(a.ID, b.ID)
		})
		n := len(ordered)
		for i, k := range ordered {
			weights[k.ID] = float64(n - i)
		}
	default:
		for _, k := range keys {
			weights[k.ID] = 1
		}
	}
	return weights
}
