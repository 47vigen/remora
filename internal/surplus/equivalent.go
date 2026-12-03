package surplus

import "github.com/47vigen/remora/internal/prices"

// Equivalent supplies Surplus direct list prices from a Worker's cached /v1/models and /api/markets snapshots.
type Equivalent struct {
	w *Worker
}

// NewEquivalent constructs an Equivalent source backed by w.
func NewEquivalent(w *Worker) *Equivalent {
	return &Equivalent{w: w}
}

// Equivalent returns the direct USD-per-1M-token rates for model when known, else ok=false so the pricer falls back
// to the daily price catalogue. Missing cache read/write rates default to direct input, matching prices.Catalog.
func (e *Equivalent) Equivalent(_, model string) (prices.Price, bool) {
	if e == nil || e.w == nil {
		return prices.Price{}, false
	}
	in, out, cr, cw, ok := e.w.directPrice(model)
	if !ok {
		return prices.Price{}, false
	}
	inputUSD := float64(in) / 1e6
	p := prices.Price{
		Input:      inputUSD,
		Output:     float64(out) / 1e6,
		CacheRead:  inputUSD,
		CacheWrite: inputUSD,
	}
	if cr != nil {
		p.CacheRead = float64(*cr) / 1e6
	}
	if cw != nil {
		p.CacheWrite = float64(*cw) / 1e6
	}
	return p, true
}
