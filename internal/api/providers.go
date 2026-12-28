package api

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/cooling"
	"github.com/47vigen/remora/internal/stats"
	"github.com/47vigen/remora/internal/store"
	"github.com/47vigen/remora/internal/surplus"
)

// providerNamePattern: provider names prefix "<provider>/<model>" refs, so they are lower-case slugs.
var providerNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// providerTests remembers each provider's last test result, in memory: a restart forgets them and the status
// goes back to "unknown".
type providerTests struct {
	mu sync.Mutex
	ok map[string]bool
}

func (p *providerTests) set(name string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ok == nil {
		p.ok = map[string]bool{}
	}
	p.ok[name] = ok
}

func (p *providerTests) forget(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.ok, name)
}

func (p *providerTests) get(name string) (ok, tested bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ok, tested = p.ok[name]
	return ok, tested
}

// providerHealth is what a provider's status is computed from: the models aliases reach on each provider, and
// the targets cooling now.
type providerHealth struct {
	models  map[string]map[string]bool // provider → model → cooling
	tests   *providerTests
	enabled bool
}

// health collects the alias targets and the cooling snapshot. Without an Aliases port, status rests on tests only.
func (s *Server) health(ctx context.Context) (providerHealth, error) {
	h := providerHealth{models: map[string]map[string]bool{}, tests: &s.tests}
	if s.d.Aliases == nil {
		return h, nil
	}
	members, err := s.d.Aliases.Cooling(ctx)
	if err != nil {
		return h, err
	}
	if len(members) == 0 {
		return h, nil // nothing cooling: the models do not matter
	}
	h.enabled = true
	cool := map[alias.Target]bool{}
	for _, c := range members {
		cool[c.Target] = !cooling.IsSlow(c.Reason) // a slow member still answers
	}
	reached, err := s.aliasesByTarget(ctx)
	if err != nil {
		return h, err
	}
	for t := range reached {
		if h.models[t.Provider] == nil {
			h.models[t.Provider] = map[string]bool{}
		}
		h.models[t.Provider][t.Model] = cool[t] || cool[alias.Target{Provider: t.Provider, Model: alias.AnyModel}]
	}
	return h, nil
}

// status: "down" when the last test failed or every model the aliases reach on it is cooling, "degraded" when
// some are, else "ok" after a passing test and "unknown" before the first.
func (h providerHealth) status(name string) gen.ProviderStatus {
	ok, tested := h.tests.get(name)
	if tested && !ok {
		return gen.ProviderStatusDown
	}
	if h.enabled {
		models, cooling := h.models[name], 0
		for _, c := range models {
			if c {
				cooling++
			}
		}
		switch {
		case cooling > 0 && cooling == len(models):
			return gen.ProviderStatusDown
		case cooling > 0:
			return gen.ProviderStatusDegraded
		}
	}
	if tested {
		return gen.ProviderStatusOk
	}
	return gen.ProviderStatusUnknown
}

type keyMetrics struct {
	now      time.Time
	cooling  map[string]time.Time
	usage    map[string]stats.KeyUse
	failures func(id string, now time.Time) (int, time.Time)
}

func (s *Server) keyMetrics(ctx context.Context) (keyMetrics, error) {
	km := keyMetrics{
		now:      s.now(),
		cooling:  map[string]time.Time{},
		failures: s.d.KeyFailures,
	}
	if s.d.KeyCooling != nil {
		for _, c := range s.d.KeyCooling() {
			km.cooling[c.KeyID] = c.Until
		}
	}
	switch {
	case s.d.KeyUsage != nil:
		u, err := s.d.KeyUsage(ctx, km.now)
		if err != nil {
			return keyMetrics{}, err
		}
		km.usage = u
	case s.d.Stats != nil:
		u, err := s.d.Stats.KeyUsage(ctx, km.now)
		if err != nil {
			return keyMetrics{}, err
		}
		km.usage = u
	}
	return km, nil
}

// toGenProvider maps a provider to its answer: key metadata only, never a secret value.
func (s *Server) toGenProvider(p Provider, h providerHealth, km keyMetrics) gen.Provider {
	keys := make([]gen.ProviderKey, 0, len(p.Keys))
	for _, k := range p.Keys {
		gk := gen.ProviderKey{Name: k.Name}
		if k.ID != "" {
			id := k.ID
			gk.Id = &id
		}
		if k.Priority != nil {
			prio := *k.Priority
			gk.Priority = &prio
		}
		state := gen.ProviderKeyStateActive
		switch {
		case !k.Enabled:
			state = gen.ProviderKeyStateOff
		case k.DisabledReason != "":
			state = gen.ProviderKeyStateDisabled
			reason := k.DisabledReason
			gk.DisabledReason = &reason
		default:
			if until, ok := km.cooling[k.ID]; ok {
				state = gen.ProviderKeyStateCooling
				u := until
				gk.CoolingUntil = &u
			}
		}
		gk.State = &state
		var served int
		if u, ok := km.usage[k.ID]; ok {
			served = int(u.Served24h)
			if !u.LastUsed.IsZero() {
				t := u.LastUsed
				gk.LastUsedAt = &t
			}
		}
		gk.Served24h = &served
		var failures int
		if km.failures != nil && k.ID != "" {
			var lastFail time.Time
			failures, lastFail = km.failures(k.ID, km.now)
			if !lastFail.IsZero() && (gk.LastUsedAt == nil || lastFail.After(*gk.LastUsedAt)) {
				t := lastFail
				gk.LastUsedAt = &t
			}
		}
		gk.Failures24h = &failures
		keys = append(keys, gk)
	}
	n, st, apn := len(keys), h.status(p.Name), p.AllowPrivateNetwork
	ks := gen.RoutingStrategy(cmp.Or(p.KeyStrategy, alias.StrategyRandom))
	out := gen.Provider{
		Name: p.Name, Kind: gen.ProviderKind(p.Kind), KeyStrategy: &ks, Keys: &keys, KeyCount: &n, Status: &st,
		AllowPrivateNetwork: &apn,
	}
	if p.Type != "" {
		out.Type = &p.Type
	}
	if p.BaseURL != "" {
		out.BaseUrl = &p.BaseURL
	}
	if p.Kind == string(store.KindSurplus) {
		if p.MinDiscount != nil && *p.MinDiscount != 0 {
			v := *p.MinDiscount
			out.MinDiscount = &v
		}
		z := p.ZDR
		out.Zdr = &z
		if s.d.Surplus != nil {
			if b, ok := s.d.Surplus.Balance(p.Name); ok && (b.Err == "" || b.CreditMicroUSD > 0) {
				usd := float64(b.CreditMicroUSD) / 1e6
				out.BalanceUsd = &usd
			}
		}
	}
	return out
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// fromGenProvider validates a request body and maps it to a provider. On create every key needs a value; on
// update a key without one keeps its stored secret, and no keys at all keep every stored key.
func fromGenProvider(b *gen.Provider, create bool) (Provider, error) {
	if b == nil {
		return Provider{}, badRequest("a provider body is required")
	}
	if !providerNamePattern.MatchString(b.Name) {
		return Provider{}, badRequest("name must be 1 to 63 lower-case letters, digits or '-', starting with a letter or digit")
	}
	if !b.Kind.Valid() {
		return Provider{}, badRequest(fmt.Sprintf("kind must be one of builtin, openai-compatible, typesafe-compatible, soniox, surplus; got %q", b.Kind))
	}
	p := Provider{
		Name: b.Name, Kind: string(b.Kind), Type: deref(b.Type), BaseURL: deref(b.BaseUrl),
		AllowPrivateNetwork: deref(b.AllowPrivateNetwork),
	}
	switch {
	case b.Kind == gen.ProviderKindBuiltin && p.Type == "":
		return Provider{}, badRequest("a builtin provider needs a type")
	case b.Kind != gen.ProviderKindBuiltin && p.Type != "":
		return Provider{}, badRequest("type is only for builtin providers")
	case (b.Kind == gen.ProviderKindOpenaiCompatible || b.Kind == gen.ProviderKindTypesafeCompatible) && p.BaseURL == "":
		return Provider{}, badRequest(fmt.Sprintf("a %s provider needs a base_url", b.Kind))
	case b.Kind == gen.ProviderKindSurplus && p.BaseURL != "":
		return Provider{}, badRequest("a surplus provider takes no base_url; its address is fixed")
	}
	if b.MinDiscount != nil {
		if b.Kind != gen.ProviderKindSurplus {
			return Provider{}, badRequest("min_discount is only for surplus providers")
		}
		if *b.MinDiscount < 0 || *b.MinDiscount > 100 {
			return Provider{}, badRequest("min_discount must be between 0 and 100")
		}
		if *b.MinDiscount > 0 {
			v := *b.MinDiscount
			p.MinDiscount = &v
		}
	}
	if deref(b.Zdr) {
		if b.Kind != gen.ProviderKindSurplus {
			return Provider{}, badRequest("zdr is only for surplus providers")
		}
		p.ZDR = true
	}
	p.KeyStrategy = alias.StrategyRandom
	if b.KeyStrategy != nil {
		if p.KeyStrategy = alias.Strategy(*b.KeyStrategy); !p.KeyStrategy.Valid() {
			return Provider{}, badStrategy(p.KeyStrategy)
		}
	}
	seen := map[string]bool{}
	for _, k := range deref(b.Keys) {
		v := deref(k.Value)
		switch {
		case k.Name == "":
			return Provider{}, badRequest("every key needs a name")
		case seen[k.Name]:
			return Provider{}, badRequest(fmt.Sprintf("key %q appears twice", k.Name))
		case create && v == "":
			return Provider{}, badRequest(fmt.Sprintf("key %q needs a value", k.Name))
		case k.Priority != nil && *k.Priority < 0:
			return Provider{}, badRequest(fmt.Sprintf("key %q priority must not be negative", k.Name))
		}
		seen[k.Name] = true
		var prio *int
		if k.Priority != nil {
			prio = new(*k.Priority)
		}
		p.Keys = append(p.Keys, ProviderKey{Name: k.Name, Value: v, Enabled: true, Priority: prio})
	}
	return p, nil
}

// ListProviders lists providers, filtered by kind, type and a name search, one page at a time.
func (s *Server) ListProviders(ctx context.Context, req gen.ListProvidersRequestObject) (gen.ListProvidersResponseObject, error) {
	if s.d.Providers == nil {
		return nil, errNotImplemented
	}
	all, err := s.d.Providers.List(ctx)
	if err != nil {
		return nil, err
	}
	h, err := s.health(ctx)
	if err != nil {
		return nil, err
	}
	km, err := s.keyMetrics(ctx)
	if err != nil {
		return nil, err
	}
	pr := req.Params
	var out []gen.Provider
	for _, p := range all {
		if pr.Kind != nil && string(*pr.Kind) != p.Kind ||
			pr.Kinds != nil && !slices.Contains(*pr.Kinds, gen.ProviderKind(p.Kind)) ||
			pr.Type != nil && *pr.Type != p.Type ||
			pr.Status != nil && *pr.Status != h.status(p.Name) || !matches(pr.Q, p.Name) {
			continue
		}
		out = append(out, s.toGenProvider(p, h, km))
	}
	items, total := page(out, pr.Limit, pr.Offset)
	return gen.ListProviders200JSONResponse{Items: items, Total: total}, nil
}

// CreateProvider creates a provider.
func (s *Server) CreateProvider(ctx context.Context, req gen.CreateProviderRequestObject) (gen.CreateProviderResponseObject, error) {
	if s.d.Providers == nil {
		return nil, errNotImplemented
	}
	p, err := fromGenProvider(req.Body, true)
	if err != nil {
		return nil, err
	}
	if p, err = s.d.Providers.Create(ctx, p); err != nil {
		return nil, err
	}
	s.tests.forget(p.Name)
	h, err := s.health(ctx)
	if err != nil {
		return nil, err
	}
	km, err := s.keyMetrics(ctx)
	if err != nil {
		return nil, err
	}
	return gen.CreateProvider201JSONResponse(s.toGenProvider(p, h, km)), nil
}

// GetProvider returns a provider.
func (s *Server) GetProvider(ctx context.Context, req gen.GetProviderRequestObject) (gen.GetProviderResponseObject, error) {
	if s.d.Providers == nil {
		return nil, errNotImplemented
	}
	p, err := s.d.Providers.Get(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	h, err := s.health(ctx)
	if err != nil {
		return nil, err
	}
	km, err := s.keyMetrics(ctx)
	if err != nil {
		return nil, err
	}
	return gen.GetProvider200JSONResponse(s.toGenProvider(p, h, km)), nil
}

// GetProviderModels returns known models with the provider name used by clients.
func (s *Server) GetProviderModels(ctx context.Context, req gen.GetProviderModelsRequestObject) (gen.GetProviderModelsResponseObject, error) {
	if s.d.Providers == nil {
		return nil, errNotImplemented
	}
	p, err := s.d.Providers.Get(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	var models []string
	if p.Kind == string(store.KindSurplus) {
		if s.d.Surplus == nil {
			return nil, errNotImplemented
		}
		models = s.d.Surplus.Models()
	} else {
		models, err = s.d.Providers.Models(ctx, req.Name)
		if err != nil {
			return nil, err
		}
	}
	refs := make([]string, 0, len(models))
	for _, model := range models {
		refs = append(refs, req.Name+"/"+model)
	}
	return gen.GetProviderModels200JSONResponse{Models: refs}, nil
}

// GetProviderMarket returns a Surplus provider's cached market snapshot.
func (s *Server) GetProviderMarket(ctx context.Context, req gen.GetProviderMarketRequestObject) (gen.GetProviderMarketResponseObject, error) {
	if s.d.Providers == nil {
		return nil, errNotImplemented
	}
	p, err := s.d.Providers.Get(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	if p.Kind != string(store.KindSurplus) {
		return nil, fmt.Errorf("%w: provider %s is not surplus", store.ErrNotFound, req.Name)
	}
	if s.d.Surplus == nil {
		return nil, errNotImplemented
	}
	quotes, at, lastErr := s.d.Surplus.MarketStatus()
	models := make([]gen.MarketModel, 0, len(quotes))
	for _, id := range slices.Sorted(maps.Keys(quotes)) {
		models = append(models, toMarketModel(id, quotes[id]))
	}
	var fetchedAt *time.Time
	if !at.IsZero() {
		fetchedAt = &at
	}
	var errPtr *string
	if lastErr != "" {
		errPtr = &lastErr
	}
	return gen.GetProviderMarket200JSONResponse{FetchedAt: fetchedAt, Error: errPtr, Models: models}, nil
}

func microToUSD(micro *int64) *float64 {
	if micro == nil {
		return nil
	}
	v := float64(*micro) / 1e6
	return &v
}

func toMarketModel(model string, q surplus.Quote) gen.MarketModel {
	out := gen.MarketModel{
		Model:            model,
		Input:            microToUSD(q.Input),
		Output:           microToUSD(q.Output),
		CacheRead:        microToUSD(q.CacheRead),
		CacheWrite:       microToUSD(q.CacheWrite),
		DirectInput:      microToUSD(q.DirectInput),
		DirectOutput:     microToUSD(q.DirectOutput),
		DirectCacheRead:  microToUSD(q.DirectCacheRead),
		DirectCacheWrite: microToUSD(q.DirectCacheWrite),
		HealthySellers:   q.HealthySellers,
	}
	if q.DiscountPct != nil {
		d := *q.DiscountPct
		out.DiscountPct = &d
	}
	if q.Trend != nil {
		out.Trend = &gen.MarketTrend{
			CurrentPct:  q.Trend.CurrentPct,
			PreviousPct: q.Trend.PreviousPct,
			Direction:   q.Trend.Direction,
		}
	}
	return out
}

// UpdateProvider replaces a provider. Keys sent without a value keep their stored secret; no keys keep them all.
func (s *Server) UpdateProvider(ctx context.Context, req gen.UpdateProviderRequestObject) (gen.UpdateProviderResponseObject, error) {
	if s.d.Providers == nil {
		return nil, errNotImplemented
	}
	if req.Body != nil && req.Body.Name == "" {
		req.Body.Name = req.Name
	}
	p, err := fromGenProvider(req.Body, false)
	if err != nil {
		return nil, err
	}
	if p.Name != req.Name {
		return nil, badRequest("a provider cannot be renamed; the body's name must match the path")
	}
	if p, err = s.d.Providers.Update(ctx, p); err != nil {
		return nil, err
	}
	h, err := s.health(ctx)
	if err != nil {
		return nil, err
	}
	km, err := s.keyMetrics(ctx)
	if err != nil {
		return nil, err
	}
	return gen.UpdateProvider200JSONResponse(s.toGenProvider(p, h, km)), nil
}

// EnableProviderKey re-enables a disabled provider key and clears any cooldown.
func (s *Server) EnableProviderKey(ctx context.Context, req gen.EnableProviderKeyRequestObject) (gen.EnableProviderKeyResponseObject, error) {
	if s.d.Providers == nil {
		return nil, errNotImplemented
	}
	if err := s.d.Providers.EnableKey(ctx, req.Name, req.Key); err != nil {
		return nil, err
	}
	p, err := s.d.Providers.Get(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	h, err := s.health(ctx)
	if err != nil {
		return nil, err
	}
	km, err := s.keyMetrics(ctx)
	if err != nil {
		return nil, err
	}
	return gen.EnableProviderKey200JSONResponse(s.toGenProvider(p, h, km)), nil
}

// DeleteProvider deletes a provider.
func (s *Server) DeleteProvider(ctx context.Context, req gen.DeleteProviderRequestObject) (gen.DeleteProviderResponseObject, error) {
	if s.d.Providers == nil {
		return nil, errNotImplemented
	}
	if err := s.d.Providers.Delete(ctx, req.Name); err != nil {
		return nil, err
	}
	s.tests.forget(req.Name)
	return gen.DeleteProvider204Response{}, nil
}

// TestProvider sends a small request to the provider and remembers whether it passed, for the provider's status.
// A failing upstream is a 200 answer with ok false; only a failure to run the test is an error.
func (s *Server) TestProvider(ctx context.Context, req gen.TestProviderRequestObject) (gen.TestProviderResponseObject, error) {
	if s.d.Providers == nil {
		return nil, errNotImplemented
	}
	r, err := s.d.Providers.Test(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	s.tests.set(req.Name, r.OK)
	return gen.TestProvider200JSONResponse{Ok: r.OK, LatencyMs: int(r.Latency.Milliseconds()), Message: r.Message}, nil
}
