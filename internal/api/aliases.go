package api

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/cooling"
	"github.com/47vigen/remora/internal/costroute"
	"github.com/47vigen/remora/internal/engine/cliproxyapi"
	"github.com/47vigen/remora/internal/store"
	"github.com/47vigen/remora/internal/surplus"
)

// toGenAlias maps an alias to its answer. Lists are never null.
func toGenAlias(a alias.Alias) gen.Alias {
	members := make([]string, 0, len(a.Members))
	for _, m := range a.Members {
		members = append(members, m.Ref)
	}
	out := gen.Alias{
		Name: a.Name, Kind: gen.AliasKind(a.Kind), Members: members,
		Capabilities: append([]string{}, a.Capabilities...),
	}
	if a.ContextWindow > 0 {
		cw := a.ContextWindow
		out.ContextWindow = &cw
	}
	st := gen.AliasStrategy(cmp.Or(a.Strategy, alias.StrategyPriority))
	out.Strategy = &st
	if a.CostMix != nil {
		out.CostMix = &gen.CostMix{In: a.CostMix.In, Out: a.CostMix.Out, Cache: a.CostMix.Cache}
	}
	if a.AttemptTimeoutSeconds > 0 {
		out.AttemptTimeoutSeconds = &a.AttemptTimeoutSeconds
	}
	return out
}

// fromGenAlias validates a request body and maps it to an alias. Whether the members resolve (no cycle, not too
// deep, no unknown alias) is the Aliases port's check.
func fromGenAlias(b *gen.Alias) (alias.Alias, error) {
	if b == nil {
		return alias.Alias{}, badRequest("an alias body is required")
	}
	if err := alias.ValidName(b.Name); err != nil {
		return alias.Alias{}, badRequest(fmt.Sprintf("invalid alias name %q: use letters, digits and . _ : / -, up to 128 characters", b.Name))
	}
	if !b.Kind.Valid() {
		return alias.Alias{}, badRequest(fmt.Sprintf("kind must be one of chat, embeddings, transcription, decisions; got %q", b.Kind))
	}
	if len(b.Members) == 0 {
		return alias.Alias{}, badRequest("an alias needs at least one member")
	}
	a := alias.Alias{Name: b.Name, Kind: alias.Kind(b.Kind), Capabilities: b.Capabilities}
	for _, m := range b.Members {
		if m == "" {
			return alias.Alias{}, badRequest("a member cannot be empty")
		}
		if err := alias.CheckThinking(m, cliproxyapi.IsSubscription); err != nil {
			return alias.Alias{}, badRequest(err.Error())
		}
		a.Members = append(a.Members, alias.Member{Ref: m})
	}
	if b.ContextWindow != nil {
		if *b.ContextWindow < 0 {
			return alias.Alias{}, badRequest("context_window cannot be negative")
		}
		a.ContextWindow = *b.ContextWindow
	}
	a.Strategy = alias.StrategyPriority
	if b.Strategy != nil {
		if a.Strategy = alias.Strategy(*b.Strategy); !a.Strategy.ValidForAlias() {
			return alias.Alias{}, badAliasStrategy(a.Strategy)
		}
	}
	if b.CostMix != nil {
		if a.Strategy != alias.StrategyCost {
			return alias.Alias{}, badRequest("cost_mix applies only to strategy cost")
		}
		mix := alias.CostMix{In: b.CostMix.In, Out: b.CostMix.Out, Cache: b.CostMix.Cache}
		if !mix.Valid() {
			return alias.Alias{}, badRequest("cost_mix: shares must be ≥ 0 and add up to more than 0")
		}
		a.CostMix = &mix
	}
	if b.AttemptTimeoutSeconds != nil {
		if err := alias.CheckAttemptTimeout(a.Kind, *b.AttemptTimeoutSeconds); err != nil {
			return alias.Alias{}, badRequest(err.Error())
		}
		a.AttemptTimeoutSeconds = *b.AttemptTimeoutSeconds
	}
	return a, nil
}

func badAliasStrategy(st alias.Strategy) error {
	return badRequest(fmt.Sprintf("strategy must be one of priority, fill-first, round-robin, random, p2c, least-used, cost; got %q", st))
}

func badStrategy(st alias.Strategy) error {
	return badRequest(fmt.Sprintf("strategy must be one of priority, fill-first, round-robin, random, p2c, least-used; got %q", st))
}

// coolingUntil maps each target cooling for a to when it cools down (the latest, should a target be listed twice).
func (s *Server) coolingUntil(ctx context.Context, a alias.Alias) (map[alias.Target]time.Time, error) {
	cooling, err := s.d.Aliases.Cooling(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[alias.Target]time.Time, len(cooling))
	for _, c := range cooling {
		if coolsFor(c, a) && c.Until.After(out[c.Target]) {
			out[c.Target] = c.Until
		}
	}
	return out, nil
}

// coolsFor reports whether c leaves a's chain: a slow member leaves only the aliases with the
// attempt timeout it was too slow for.
func coolsFor(c Cooling, a alias.Alias) bool {
	return !cooling.IsSlow(c.Reason) || c.Reason == cooling.SlowReason(a.AttemptTimeoutSeconds)
}

// aliasesByTarget maps every target a stored alias reaches to the aliases (in list order) whose chain
// reaches it. An alias that does not compile reaches nothing.
func (s *Server) aliasesByTarget(ctx context.Context) (map[alias.Target][]alias.Alias, error) {
	all, err := s.d.Aliases.List(ctx)
	if err != nil {
		return nil, err
	}
	out := map[alias.Target][]alias.Alias{}
	for _, a := range all {
		chain, err := s.d.Aliases.Chain(ctx, a.Name)
		if err != nil {
			continue
		}
		for _, t := range chain {
			out[t] = append(out[t], a)
		}
	}
	return out, nil
}

// toChain maps compiled targets to a chain, marking cooling targets and Surplus market prices. The targets list is never null.
func (s *Server) toChain(ctx context.Context, targets []alias.Target, cooling map[alias.Target]time.Time) (gen.AliasChain, error) {
	var (
		surplusSet map[string]bool
		markets    map[string]surplus.Quote
	)
	if s.d.Surplus != nil && s.d.Providers != nil {
		ps, err := s.d.Providers.List(ctx)
		if err != nil {
			return gen.AliasChain{}, err
		}
		surplusSet = make(map[string]bool)
		for _, p := range ps {
			if p.Kind == string(store.KindSurplus) {
				surplusSet[p.Name] = true
			}
		}
		if len(surplusSet) > 0 {
			markets, _, _ = s.d.Surplus.MarketStatus()
		}
	}
	out := gen.AliasChain{Targets: make([]gen.ChainTarget, 0, len(targets))}
	for _, t := range targets {
		ct := gen.ChainTarget{Provider: t.Provider, Model: t.Model}
		until, cool := cooling[t]
		if wide, ok := cooling[alias.Target{Provider: t.Provider, Model: alias.AnyModel}]; ok && (!cool || wide.After(until)) {
			until, cool = wide, true
		}
		if cool {
			u := until
			ct.CoolingUntil = &u
		}
		if surplusSet[t.Provider] {
			if q, ok := markets[t.Model]; ok {
				mm := toMarketModel(t.Model, q)
				ct.Market = &mm
			}
		}
		out.Targets = append(out.Targets, ct)
	}
	return out, nil
}

// ListAliases lists aliases, filtered by kind and a name search, one page at a time.
func (s *Server) ListAliases(ctx context.Context, req gen.ListAliasesRequestObject) (gen.ListAliasesResponseObject, error) {
	if s.d.Aliases == nil {
		return nil, errNotImplemented
	}
	pr := req.Params
	if pr.Kind != nil && !pr.Kind.Valid() {
		return nil, badRequest(fmt.Sprintf("unknown alias kind %q", *pr.Kind))
	}
	all, err := s.d.Aliases.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []gen.Alias
	for _, a := range all {
		if pr.Kind != nil && string(*pr.Kind) != string(a.Kind) || !matches(pr.Q, a.Name) {
			continue
		}
		out = append(out, toGenAlias(a))
	}
	items, total := page(out, pr.Limit, pr.Offset)
	return gen.ListAliases200JSONResponse{Items: items, Total: total}, nil
}

// CreateAlias creates an alias.
func (s *Server) CreateAlias(ctx context.Context, req gen.CreateAliasRequestObject) (gen.CreateAliasResponseObject, error) {
	if s.d.Aliases == nil {
		return nil, errNotImplemented
	}
	a, err := fromGenAlias(req.Body)
	if err != nil {
		return nil, err
	}
	if a, err = s.d.Aliases.Put(ctx, a, true); err != nil {
		return nil, err
	}
	return gen.CreateAlias201JSONResponse(toGenAlias(a)), nil
}

// GetAlias returns an alias.
func (s *Server) GetAlias(ctx context.Context, req gen.GetAliasRequestObject) (gen.GetAliasResponseObject, error) {
	if s.d.Aliases == nil {
		return nil, errNotImplemented
	}
	a, err := s.d.Aliases.Get(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	return gen.GetAlias200JSONResponse(toGenAlias(a)), nil
}

// UpdateAlias replaces an alias. An alias cannot be renamed.
func (s *Server) UpdateAlias(ctx context.Context, req gen.UpdateAliasRequestObject) (gen.UpdateAliasResponseObject, error) {
	if s.d.Aliases == nil {
		return nil, errNotImplemented
	}
	if req.Body != nil && req.Body.Name == "" {
		req.Body.Name = req.Name
	}
	a, err := fromGenAlias(req.Body)
	if err != nil {
		return nil, err
	}
	if a.Name != req.Name {
		return nil, badRequest("an alias cannot be renamed; the body's name must match the path")
	}
	if a, err = s.d.Aliases.Put(ctx, a, false); err != nil {
		return nil, err
	}
	return gen.UpdateAlias200JSONResponse(toGenAlias(a)), nil
}

// DeleteAlias deletes an alias.
func (s *Server) DeleteAlias(ctx context.Context, req gen.DeleteAliasRequestObject) (gen.DeleteAliasResponseObject, error) {
	if s.d.Aliases == nil {
		return nil, errNotImplemented
	}
	if err := s.d.Aliases.Delete(ctx, req.Name); err != nil {
		return nil, err
	}
	return gen.DeleteAlias204Response{}, nil
}

// GetAliasChain returns a stored alias's compiled chain, each cooling target with the time it cools down.
func (s *Server) GetAliasChain(ctx context.Context, req gen.GetAliasChainRequestObject) (gen.GetAliasChainResponseObject, error) {
	if s.d.Aliases == nil {
		return nil, errNotImplemented
	}
	targets, err := s.d.Aliases.Chain(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	a, err := s.d.Aliases.Get(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	cooling, err := s.coolingUntil(ctx, a)
	if err != nil {
		return nil, err
	}
	chain, err := s.toChain(ctx, targets, cooling)
	if err != nil {
		return nil, err
	}
	if s.d.CostRanker != nil && a.Strategy == alias.StrategyCost {
		chain.Cost = toCostView(s.d.CostRanker.Explain(a, targetRefs(s.availableTargets(targets)), cooling))
	}
	return gen.GetAliasChain200JSONResponse(chain), nil
}

// CompileAlias compiles an unsaved alias against the stored ones; nothing is stored.
func (s *Server) CompileAlias(ctx context.Context, req gen.CompileAliasRequestObject) (gen.CompileAliasResponseObject, error) {
	if s.d.Aliases == nil {
		return nil, errNotImplemented
	}
	a, err := fromGenAlias(req.Body)
	if err != nil {
		return nil, err
	}
	targets, err := s.d.Aliases.Compile(ctx, a)
	if err != nil {
		return nil, err
	}
	cooling, err := s.coolingUntil(ctx, a)
	if err != nil {
		return nil, err
	}
	chain, err := s.toChain(ctx, targets, cooling)
	if err != nil {
		return nil, err
	}
	if s.d.CostRanker != nil && a.Strategy == alias.StrategyCost {
		chain.Cost = toCostView(s.d.CostRanker.Explain(a, targetRefs(s.availableTargets(targets)), cooling))
	}
	return gen.CompileAlias200JSONResponse(chain), nil
}

func (s *Server) availableTargets(targets []alias.Target) []alias.Target {
	if s.d.Available == nil || len(targets) == 0 {
		return targets
	}
	if kept, _ := s.d.Available(slices.Clone(targets)); len(kept) > 0 {
		return kept
	}
	return targets
}

func targetRefs(targets []alias.Target) []string {
	refs := make([]string, 0, len(targets))
	seen := make(map[alias.Target]bool, len(targets))
	for _, t := range targets {
		if seen[t] {
			continue
		}
		seen[t] = true
		refs = append(refs, t.Provider+"/"+t.Model)
	}
	return refs
}

func toCostView(v costroute.View) *gen.CostView {
	members := make([]gen.CostMember, 0, len(v.Members))
	for _, m := range v.Members {
		cm := gen.CostMember{
			Ref:   m.Ref,
			State: gen.CostMemberState(m.State),
		}
		if m.EffectiveUSD != nil {
			usd := *m.EffectiveUSD
			cm.EffectiveUsdPerMtok = &usd
		}
		if m.DiscountPct != nil {
			dp := *m.DiscountPct
			cm.DiscountPct = &dp
		}
		if m.Trend != nil {
			tr := *m.Trend
			cm.Trend = &tr
		}
		if m.HealthySellers != nil {
			hs := *m.HealthySellers
			cm.HealthySellers = &hs
		}
		members = append(members, cm)
	}
	out := &gen.CostView{
		Mix: gen.CostMix{
			In:    v.Mix.In,
			Out:   v.Mix.Out,
			Cache: v.Mix.Cache,
		},
		MixSource: gen.CostViewMixSource(v.MixSource),
		Members:   members,
		Reason:    v.Reason,
	}
	if v.Pick != "" {
		pick := v.Pick
		out.Pick = &pick
	}
	return out
}

// ListCooling lists the cooling targets, each with the aliases whose chain reaches it, one page at a time. The
// search matches the provider, the model, "<provider>/<model>", the reason and the alias names.
func (s *Server) ListCooling(ctx context.Context, req gen.ListCoolingRequestObject) (gen.ListCoolingResponseObject, error) {
	if s.d.Aliases == nil {
		return nil, errNotImplemented
	}
	cooling, err := s.d.Aliases.Cooling(ctx)
	if err != nil {
		return nil, err
	}
	var usedBy map[alias.Target][]alias.Alias
	if len(cooling) > 0 {
		if usedBy, err = s.aliasesByTarget(ctx); err != nil {
			return nil, err
		}
	}
	out := make([]gen.Cooling, 0, len(cooling))
	for _, c := range cooling {
		names := []string{}
		for _, a := range usedBy[c.Target] {
			if coolsFor(c, a) {
				names = append(names, a.Name)
			}
		}
		slices.Sort(names)
		fields := append([]string{c.Target.Provider, c.Target.Model, c.Target.Provider + "/" + c.Target.Model, c.Reason}, names...)
		if !matches(req.Params.Q, fields...) {
			continue
		}
		out = append(out, gen.Cooling{
			Provider: c.Target.Provider, Model: c.Target.Model, Until: c.Until, Reason: c.Reason, Aliases: names,
		})
	}
	slices.SortFunc(out, func(a, b gen.Cooling) int {
		return cmp.Or(a.Until.Compare(b.Until), cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model))
	})
	items, total := page(out, req.Params.Limit, req.Params.Offset)
	return gen.ListCooling200JSONResponse{Items: items, Total: total}, nil
}
