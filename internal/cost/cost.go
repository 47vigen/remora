package cost

import (
	"context"
	"fmt"
	"maps"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/prices"
	"github.com/47vigen/remora/internal/reconcile"
	"github.com/47vigen/remora/internal/store"
)

// State describes how a request's cost was determined.
type State string

// Cost states.
const (
	StateExact     State = "exact"
	StateEstimated State = "estimated"
	StateUnpriced  State = "unpriced"
)

// Source reads a provider's real charge for one row. ok=false means the charge is not known (yet): the row stays
// unpriced.
type Source interface {
	Actual(row bifrost.Log) (usd float64, ok bool)
}

// EquivalentSource supplies a provider model's equivalent list price. ok=false falls back to the catalogue.
type EquivalentSource interface {
	Equivalent(provider, model string) (prices.Price, bool)
}

// Deps supplies the read dependencies of a Pricer.
type Deps struct {
	Providers func(ctx context.Context) ([]store.Provider, error)
	Billings  func(ctx context.Context) ([]store.Billing, error)
	Overrides func(ctx context.Context) ([]store.PriceOverride, error)
	Catalog   func() *prices.Catalog
	Since     time.Time
}

type overrideKey struct {
	provider string
	model    string
}

type state struct {
	providers map[string]store.Provider
	billings  map[string]billingEntry
	overrides map[overrideKey]string
}

// Pricer turns engine log rows into store.RequestCost records without locks or I/O on the hot path.
type Pricer struct {
	deps         Deps
	state        atomic.Pointer[state]
	srcMu        sync.Mutex
	sources      atomic.Pointer[map[Mode]Source]
	equivSources atomic.Pointer[map[Mode]EquivalentSource]
}

// New constructs a Pricer with an empty cached state until Refresh is called.
func New(d Deps) *Pricer {
	p := &Pricer{deps: d}
	p.state.Store(&state{})
	return p
}

// Refresh reloads providers, billings, and price overrides and swaps them in atomically.
func (p *Pricer) Refresh(ctx context.Context) error {
	next := &state{
		providers: make(map[string]store.Provider),
		billings:  make(map[string]billingEntry),
		overrides: make(map[overrideKey]string),
	}
	if p.deps.Providers != nil {
		provs, err := p.deps.Providers(ctx)
		if err != nil {
			return fmt.Errorf("cost: load providers: %w", err)
		}
		for _, prov := range provs {
			next.providers[prov.Name] = prov
		}
	}
	if p.deps.Billings != nil {
		billings, err := p.deps.Billings(ctx)
		if err != nil {
			return fmt.Errorf("cost: load billings: %w", err)
		}
		for _, b := range billings {
			next.billings[b.Provider] = billingEntry{
				mode: Mode(b.Mode),
				fee:  cloneFloat(b.MonthlyFeeUSD),
			}
		}
	}
	if p.deps.Overrides != nil {
		overrides, err := p.deps.Overrides(ctx)
		if err != nil {
			return fmt.Errorf("cost: load price overrides: %w", err)
		}
		for _, o := range overrides {
			next.overrides[overrideKey{provider: o.Provider, model: o.Model}] = o.PriceAs
		}
	}
	p.state.Store(next)
	return nil
}

// SetSource registers or clears (when s is nil) a custom actual-cost Source for billing mode m.
func (p *Pricer) SetSource(m Mode, s Source) {
	p.srcMu.Lock()
	defer p.srcMu.Unlock()
	next := make(map[Mode]Source)
	if cur := p.sources.Load(); cur != nil {
		maps.Copy(next, *cur)
	}
	if s == nil {
		delete(next, m)
	} else {
		next[m] = s
	}
	p.sources.Store(&next)
}

// SetEquivalentSource registers or clears (when s is nil) a custom EquivalentSource for billing mode m.
func (p *Pricer) SetEquivalentSource(m Mode, s EquivalentSource) {
	p.srcMu.Lock()
	defer p.srcMu.Unlock()
	next := make(map[Mode]EquivalentSource)
	if cur := p.equivSources.Load(); cur != nil {
		maps.Copy(next, *cur)
	}
	if s == nil {
		delete(next, m)
	} else {
		next[m] = s
	}
	p.equivSources.Store(&next)
}

// Equivalent resolves the list-price rates for a public provider and model, applying overrides, mode equivalent
// sources, and builtin type lookup.
func (p *Pricer) Equivalent(provider, model string) (prices.Price, bool) {
	return p.equivalent(p.loadState(), provider, model)
}

func (p *Pricer) equivalent(st *state, provider, model string) (prices.Price, bool) {
	var cat *prices.Catalog
	if p.deps.Catalog != nil {
		cat = p.deps.Catalog()
	}
	if priceAs, ok := st.overrides[overrideKey{provider: provider, model: model}]; ok {
		if cat == nil {
			return prices.Price{}, false
		}
		src, m, cutOK := strings.Cut(priceAs, "/")
		if !cutOK || src == "" || m == "" {
			return prices.Price{}, false
		}
		return cat.Lookup(src, m)
	}
	if es := p.equivSource(p.mode(st, provider)); es != nil {
		if price, ok := es.Equivalent(provider, model); ok {
			return price, true
		}
	}
	if cat == nil {
		return prices.Price{}, false
	}
	if prov, ok := st.providers[provider]; ok && prov.Kind == store.KindBuiltin {
		if src, ok := prices.TypeSources[prov.Type]; ok {
			if price, ok := cat.Lookup(src, model); ok {
				return price, true
			}
		}
	}
	price, _, ok := cat.Find(model)
	return price, ok
}

// Price computes the actual and equivalent USD costs and states for a terminal engine log row.
func (p *Pricer) Price(row bifrost.Log) store.RequestCost {
	target := reconcile.FromEngineTarget(row.Provider, row.Model)
	rc := store.RequestCost{
		LogID:    row.ID,
		At:       row.Timestamp.UTC(),
		Provider: target.Provider,
		Model:    target.Model,
		KeyID:    row.SelectedKeyID,
	}

	if row.TokenUsage == nil && (row.Status == "error" || row.Status == "cancelled") {
		rc.ActualUSD = new(0.0)
		rc.EquivalentUSD = new(0.0)
		rc.ActualState = string(StateExact)
		rc.EquivalentState = string(StateExact)
		return p.applySince(rc, row.Timestamp)
	}

	st := p.loadState()

	var (
		equivCost float64
		hasEquiv  bool
	)
	if row.TokenUsage != nil {
		if price, ok := p.equivalent(st, target.Provider, target.Model); ok {
			equivCost = tokenCost(row.TokenUsage, price)
			hasEquiv = true
		}
	}
	if hasEquiv {
		rc.EquivalentUSD = new(equivCost)
		rc.EquivalentState = string(StateExact)
	} else {
		rc.EquivalentState = string(StateUnpriced)
	}

	mode := p.mode(st, target.Provider)
	switch {
	case mode == ModeFree || mode == ModeSubscription:
		rc.ActualUSD = new(0.0)
		rc.ActualState = string(StateExact)
	case p.source(mode) != nil:
		if usd, ok := p.source(mode).Actual(row); ok && validNonNegative(usd) {
			rc.ActualUSD = new(usd)
			rc.ActualState = string(StateExact)
		} else {
			rc.ActualState = string(StateUnpriced)
		}
	case mode == ModeMetered:
		if usd, ok := row.TokenUsage.UpstreamCharge(); ok {
			rc.ActualUSD = new(usd)
			rc.ActualState = string(StateExact)
		} else if hasEquiv {
			rc.ActualUSD = new(equivCost)
			rc.ActualState = string(StateEstimated)
		} else if usd, ok := validPositivePtr(row.Cost); ok {
			rc.ActualUSD = new(usd)
			rc.ActualState = string(StateEstimated)
		} else {
			rc.ActualState = string(StateUnpriced)
		}
	default:
		rc.ActualState = string(StateUnpriced)
	}

	return p.applySince(rc, row.Timestamp)
}

func (p *Pricer) loadState() *state {
	if st := p.state.Load(); st != nil {
		return st
	}
	return &state{}
}

func (p *Pricer) mode(st *state, provider string) Mode {
	if b, ok := st.billings[provider]; ok {
		return b.mode
	}
	return defaultMode(provider, st)
}

func (p *Pricer) source(m Mode) Source {
	cur := p.sources.Load()
	if cur == nil {
		return nil
	}
	return (*cur)[m]
}

func (p *Pricer) equivSource(m Mode) EquivalentSource {
	cur := p.equivSources.Load()
	if cur == nil {
		return nil
	}
	return (*cur)[m]
}

func (p *Pricer) applySince(rc store.RequestCost, ts time.Time) store.RequestCost {
	if !p.deps.Since.IsZero() && ts.Before(p.deps.Since) {
		if rc.ActualState == string(StateExact) {
			rc.ActualState = string(StateEstimated)
		}
		if rc.EquivalentState == string(StateExact) {
			rc.EquivalentState = string(StateEstimated)
		}
	}
	return rc
}

func tokenCost(u *bifrost.TokenUsage, price prices.Price) float64 {
	read, write := u.Cache()
	read = max(0, read)
	write = max(0, write)
	input := max(0, u.PromptTokens-read-write)
	output := max(0, u.CompletionTokens)
	return (float64(input)*price.Input +
		float64(output)*price.Output +
		float64(read)*price.CacheRead +
		float64(write)*price.CacheWrite) / 1e6
}

func validNonNegative(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func validPositivePtr(v *float64) (float64, bool) {
	if v == nil {
		return 0, false
	}
	x := *v
	if !(x > 0) || math.IsInf(x, 0) {
		return 0, false
	}
	return x, true
}
