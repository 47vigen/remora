// Package costroute ranks a cost alias's live members by effective Surplus market price at its token mix.
package costroute

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/stats"
	"github.com/47vigen/remora/internal/surplus"
)

const (
	minLearnedRequests = 50
	mixWindow          = 7 * 24 * time.Hour
	mixRefreshInterval = time.Hour

	statePriced    = "priced"
	stateUnpriced  = "unpriced"
	stateCooling   = "cooling"
	stateNoSellers = "no-sellers"

	reasonCheapest   = "Cheapest live member at this alias's token mix."
	reasonNoSnapshot = "No market prices yet: members are tried in declared order."
	reasonNoPriced   = "No priced member is live: the first other member in declared order."
	reasonAllDropped = "Every Surplus member has no healthy sellers: declared order."
)

var defaultMix = alias.CostMix{In: 0.75, Out: 0.25, Cache: 0}

// Market supplies Surplus market quotes and readiness state.
type Market interface {
	Quote(provider, model string) (surplus.Quote, bool)
	Ready() bool
}

// MemberView describes one member's ranking state and market figures in Explain.
type MemberView struct {
	Ref            string
	State          string   // "priced" | "unpriced" | "cooling" | "no-sellers"
	EffectiveUSD   *float64 // USD per 1 M tokens at the mix; nil unless priced
	DiscountPct    *float64
	Trend          *string
	HealthySellers *int
}

// View explains how a cost alias ranks its members right now.
type View struct {
	Mix       alias.CostMix
	MixSource string       // "pinned" | "learned" | "default"
	Members   []MemberView // in ranked order, then dropped members
	Pick      string       // the member a new session gets now; "" when the chain is empty
	Reason    string       // one plain sentence
}

type ruleAttribution struct {
	alias string
	seen  time.Time
}

// Ranker orders a cost alias's live members by effective price at its token mix.
// It is safe for concurrent use.
type Ranker struct {
	market      Market
	tokens      func(ctx context.Context, since time.Time) (map[string]stats.Mix, error)
	now         func() time.Time
	mixes       atomic.Pointer[map[string]alias.CostMix]
	ruleMu      sync.Mutex
	ruleHistory map[string]ruleAttribution
	ruleAliases atomic.Pointer[map[string]string]
}

// New returns a Ranker backed by m and tokens. A nil now defaults to time.Now.
func New(m Market, tokens func(ctx context.Context, since time.Time) (map[string]stats.Mix, error), now func() time.Time) *Ranker {
	if now == nil {
		now = time.Now
	}
	return &Ranker{
		market:      m,
		tokens:      tokens,
		now:         now,
		ruleHistory: make(map[string]ruleAttribution),
	}
}

// SetRuleAliases updates the routing-rule-id -> alias-name map used when aggregating learned token mixes.
// Previously observed rule IDs are retained for mixWindow so temporarily removed member rules keep their
// attribution across the learning window.
func (r *Ranker) SetRuleAliases(ids map[string]string) {
	now := r.now()
	cutoff := now.Add(-mixWindow)
	r.ruleMu.Lock()
	for id, attr := range r.ruleHistory {
		if attr.seen.Before(cutoff) {
			delete(r.ruleHistory, id)
		}
	}
	for id, name := range ids {
		r.ruleHistory[id] = ruleAttribution{alias: name, seen: now}
	}
	cp := make(map[string]string, len(r.ruleHistory))
	for id, attr := range r.ruleHistory {
		cp[id] = attr.alias
	}
	r.ruleMu.Unlock()
	r.ruleAliases.Store(&cp)
}

// RefreshMix recomputes each alias's learned token mix over the past 7 days across every rule mapped to it.
func (r *Ranker) RefreshMix(ctx context.Context) error {
	if r.tokens == nil {
		return nil
	}
	byRule, err := r.tokens(ctx, r.now().Add(-mixWindow))
	if err != nil {
		return err
	}
	ruleMapPtr := r.ruleAliases.Load()
	var ruleMap map[string]string
	if ruleMapPtr != nil {
		ruleMap = *ruleMapPtr
	}
	totals := make(map[string]stats.Mix)
	for ruleID, m := range byRule {
		aliasName := ruleMap[ruleID]
		if aliasName == "" {
			continue
		}
		acc := totals[aliasName]
		acc.Requests += m.Requests
		acc.Input += m.Input
		acc.Output += m.Output
		acc.CacheRead += m.CacheRead
		totals[aliasName] = acc
	}
	next := make(map[string]alias.CostMix, len(totals))
	for name, tot := range totals {
		if tot.Requests < minLearnedRequests {
			continue
		}
		sum := tot.Input + tot.Output + tot.CacheRead
		if sum <= 0 {
			continue
		}
		fsum := float64(sum)
		next[name] = alias.CostMix{
			In:    float64(tot.Input) / fsum,
			Out:   float64(tot.Output) / fsum,
			Cache: float64(tot.CacheRead) / fsum,
		}
	}
	r.mixes.Store(&next)
	return nil
}

// Run refreshes learned token mixes hourly and triggers sync after each successful refresh until ctx is cancelled.
func (r *Ranker) Run(ctx context.Context, sync func(context.Context) error) {
	t := time.NewTicker(mixRefreshInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := r.RefreshMix(ctx); err == nil && sync != nil {
				_ = sync(ctx)
			}
		}
	}
}

type rankedItem struct {
	ref     string
	price   int64
	declIdx int
	priced  bool
}

// Order ranks live member refs for alias a: priced Surplus members cheapest first (ties keep declared order),
// followed by unpriced members in declared order, dropping Surplus members with zero healthy sellers.
// Without a ready market snapshot, or if every member is dropped, refs are returned in declared order with -1 prices.
func (r *Ranker) Order(a alias.Alias, refs []string) (ordered []string, prices []int64) {
	if len(refs) == 0 {
		return nil, nil
	}
	if r.market == nil || !r.market.Ready() {
		return declaredUnpriced(refs)
	}
	mix, _ := r.resolveMix(a)

	var stack [32]rankedItem
	items := stack[:0]
	if len(refs) > len(stack) {
		items = make([]rankedItem, 0, len(refs))
	}
	for i, ref := range refs {
		state, eff, _ := r.classify(ref, mix)
		switch state {
		case stateNoSellers:
			continue
		case statePriced:
			items = append(items, rankedItem{ref: ref, price: eff, declIdx: i, priced: true})
		default:
			items = append(items, rankedItem{ref: ref, price: -1, declIdx: i, priced: false})
		}
	}
	if len(items) == 0 {
		return declaredUnpriced(refs)
	}
	slices.SortFunc(items, func(x, y rankedItem) int {
		if x.priced != y.priced {
			if x.priced {
				return -1
			}
			return 1
		}
		if x.priced {
			if c := cmp.Compare(x.price, y.price); c != 0 {
				return c
			}
		}
		return cmp.Compare(x.declIdx, y.declIdx)
	})
	ordered = make([]string, len(items))
	prices = make([]int64, len(items))
	for i, it := range items {
		ordered[i] = it.ref
		prices[i] = it.price
	}
	return ordered, prices
}

type pricedMember struct {
	mv      MemberView
	eff     int64
	declIdx int
}

// Explain produces a full ranking view for alias a over refs, annotating cooling members from cooling.
func (r *Ranker) Explain(a alias.Alias, refs []string, cooling map[alias.Target]time.Time) View {
	mix, mixSource := r.resolveMix(a)
	view := View{
		Mix:       mix,
		MixSource: mixSource,
		Members:   make([]MemberView, 0, len(refs)),
	}
	ready := r.market != nil && r.market.Ready()
	if len(refs) == 0 {
		if !ready {
			view.Reason = reasonNoSnapshot
		} else {
			view.Reason = reasonNoPriced
		}
		return view
	}
	if !ready {
		var cooled []MemberView
		for _, ref := range refs {
			if isCooling(ref, cooling) {
				cooled = append(cooled, MemberView{Ref: ref, State: stateCooling})
			} else {
				view.Members = append(view.Members, MemberView{Ref: ref, State: stateUnpriced})
			}
		}
		if len(view.Members) > 0 {
			view.Pick = view.Members[0].Ref
		} else {
			view.Pick = refs[0]
		}
		view.Members = append(view.Members, cooled...)
		view.Reason = reasonNoSnapshot
		return view
	}

	var (
		priced    []pricedMember
		unpriced  []MemberView
		noSellers []MemberView
		cooled    []MemberView
	)
	for i, ref := range refs {
		if isCooling(ref, cooling) {
			mv := MemberView{Ref: ref, State: stateCooling}
			if prov, model, ok := splitRef(ref); ok {
				if q, found := r.market.Quote(prov, model); found {
					hs := q.HealthySellers
					mv.HealthySellers = &hs
					mv.DiscountPct = copyFloat64Ptr(q.DiscountPct)
					mv.Trend = trendDirectionPtr(q.Trend)
				}
			}
			cooled = append(cooled, mv)
			continue
		}
		state, eff, q := r.classify(ref, mix)
		switch state {
		case statePriced:
			usd := float64(eff) / 1e6
			hs := q.HealthySellers
			priced = append(priced, pricedMember{
				mv: MemberView{
					Ref:            ref,
					State:          statePriced,
					EffectiveUSD:   &usd,
					DiscountPct:    copyFloat64Ptr(q.DiscountPct),
					Trend:          trendDirectionPtr(q.Trend),
					HealthySellers: &hs,
				},
				eff:     eff,
				declIdx: i,
			})
		case stateNoSellers:
			hs := 0
			noSellers = append(noSellers, MemberView{
				Ref:            ref,
				State:          stateNoSellers,
				DiscountPct:    copyFloat64Ptr(q.DiscountPct),
				Trend:          trendDirectionPtr(q.Trend),
				HealthySellers: &hs,
			})
		default:
			unpriced = append(unpriced, MemberView{Ref: ref, State: stateUnpriced})
		}
	}

	slices.SortFunc(priced, func(x, y pricedMember) int {
		return cmp.Or(cmp.Compare(x.eff, y.eff), cmp.Compare(x.declIdx, y.declIdx))
	})
	for _, p := range priced {
		view.Members = append(view.Members, p.mv)
	}
	view.Members = append(view.Members, unpriced...)
	view.Members = append(view.Members, noSellers...)
	view.Members = append(view.Members, cooled...)

	switch {
	case len(priced) > 0:
		view.Pick = priced[0].mv.Ref
		view.Reason = reasonCheapest
	case len(unpriced) > 0:
		view.Pick = unpriced[0].Ref
		view.Reason = reasonNoPriced
	case len(noSellers) > 0:
		view.Pick = noSellers[0].Ref
		view.Reason = reasonAllDropped
	case len(cooled) > 0:
		view.Pick = cooled[0].Ref
		view.Reason = reasonNoPriced
	}
	return view
}

func (r *Ranker) resolveMix(a alias.Alias) (alias.CostMix, string) {
	if a.CostMix != nil && a.CostMix.Valid() {
		sum := a.CostMix.In + a.CostMix.Out + a.CostMix.Cache
		return alias.CostMix{
			In:    a.CostMix.In / sum,
			Out:   a.CostMix.Out / sum,
			Cache: a.CostMix.Cache / sum,
		}, "pinned"
	}
	if m := r.mixes.Load(); m != nil {
		if learned, ok := (*m)[a.Name]; ok {
			return learned, "learned"
		}
	}
	return defaultMix, "default"
}

func (r *Ranker) classify(ref string, mix alias.CostMix) (string, int64, surplus.Quote) {
	prov, model, ok := splitRef(ref)
	if !ok {
		return stateUnpriced, -1, surplus.Quote{}
	}
	q, found := r.market.Quote(prov, model)
	if !found {
		return stateUnpriced, -1, surplus.Quote{}
	}
	if q.HealthySellers <= 0 {
		return stateNoSellers, -1, q
	}
	var inVal, outVal, cacheVal int64
	if q.Input != nil {
		inVal = *q.Input
	}
	if q.Output != nil {
		outVal = *q.Output
	}
	if inVal == 0 && outVal == 0 {
		return stateUnpriced, -1, q
	}
	if q.CacheRead != nil {
		cacheVal = *q.CacheRead
	}
	if mix.Cache > 0 && cacheVal == 0 {
		cacheVal = inVal
	}
	eff := int64(math.Round(mix.In*float64(inVal) + mix.Out*float64(outVal) + mix.Cache*float64(cacheVal)))
	return statePriced, eff, q
}

func splitRef(ref string) (provider, model string, ok bool) {
	base := ref
	if b, _, valid := alias.ParseThinking(ref); valid {
		base = b
	}
	provider, model, ok = strings.Cut(base, "/")
	if !ok || provider == "" || model == "" {
		return "", "", false
	}
	return provider, model, true
}

func isCooling(ref string, cooling map[alias.Target]time.Time) bool {
	if len(cooling) == 0 {
		return false
	}
	rawProv, rawModel, ok := strings.Cut(ref, "/")
	if !ok || rawProv == "" || rawModel == "" {
		return false
	}
	if _, cool := cooling[alias.Target{Provider: rawProv, Model: rawModel}]; cool {
		return true
	}
	if _, cool := cooling[alias.Target{Provider: rawProv, Model: alias.AnyModel}]; cool {
		return true
	}
	if base, _, valid := alias.ParseThinking(ref); valid && base != ref {
		if prov, model, ok := strings.Cut(base, "/"); ok && prov != "" && model != "" {
			if _, cool := cooling[alias.Target{Provider: prov, Model: model}]; cool {
				return true
			}
		}
	}
	return false
}

func declaredUnpriced(refs []string) ([]string, []int64) {
	ordered := slices.Clone(refs)
	prices := make([]int64, len(refs))
	for i := range prices {
		prices[i] = -1
	}
	return ordered, prices
}

func copyFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func trendDirectionPtr(t *surplus.Trend) *string {
	if t == nil || t.Direction == "" {
		return nil
	}
	d := t.Direction
	return &d
}
