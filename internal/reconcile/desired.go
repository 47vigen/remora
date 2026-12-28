package reconcile

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/store"
	"github.com/47vigen/remora/internal/surplus"
)

// Names that link engine objects to remora's store rows.
const (
	rulePrefix = "remora:alias:"
	vkPrefix   = "remora:key:"
)

// RuleName is the routing rule name of an alias.
func RuleName(alias string) string { return rulePrefix + alias }

// MemberRuleName is the routing rule name of a spreading alias's n-th live member, n from 1. "#" never appears in an
// alias name.
func MemberRuleName(alias string, n int) string { return RuleName(alias) + "#" + strconv.Itoa(n) }

// firstHeaderCEL is how a rule's CEL tests the proxy's pick: a missing key is an evaluation error, which skips the
// rule, so the key is tested first.
const firstHeaderCEL = `"x-remora-first" in headers && headers["x-remora-first"]`

// MemberRuleCEL matches a request for the alias whose X-Remora-First names ref.
func MemberRuleCEL(alias, ref string) string {
	return RuleCEL(alias) + " && " + firstHeaderCEL + " == " + strconv.Quote(ref)
}

// DefaultRuleCEL matches a request for the alias whose X-Remora-First names none of the live refs (or is absent).
// Excluding exactly the member values keeps one alias's rules mutually exclusive, so their priorities do not matter.
func DefaultRuleCEL(alias string, refs []string) string {
	quoted := make([]string, len(refs))
	for i, r := range refs {
		quoted[i] = strconv.Quote(r)
	}
	return RuleCEL(alias) + " && !(" + firstHeaderCEL + " in [" + strings.Join(quoted, ", ") + "])"
}

// VirtualKeyName is the virtual key name of a client key.
func VirtualKeyName(clientKeyID string) string { return vkPrefix + clientKeyID }

// RuleCEL matches a request for the alias on every surface remora exposes: a bare model name parses to provider
// "" on the native routes and Anthropic, "openai" on the Responses WebSocket and "typesafe" on System One.
// The engine sees alias.EngineModel(name), never the alias name itself.
func RuleCEL(name string) string {
	return "model == " + strconv.Quote(alias.EngineModel(name)) + ` && provider in ["", "openai", "typesafe"]`
}

// isOAuthRule reports a routing rule the OAuth engine integration owns (plan 03); it is never deleted.
func isOAuthRule(name string) bool {
	return name == bifrost.OAuthProvider || strings.HasPrefix(name, bifrost.OAuthProvider+"-")
}

// engine_sync object names.
func providerObject(name string) string     { return "provider:" + name }
func keyObject(id string) string            { return "key:" + id }
func vkObject(clientKeyID string) string    { return "vk:" + clientKeyID }
func ruleObject(alias string) string        { return "rule:" + alias }
func internalRuleObject(name string) string { return "irule:" + name }

type desiredProvider struct {
	Provider bifrost.Provider
	Keys     []bifrost.Key
}

type desiredVK struct {
	ClientKeyID           string
	VK                    bifrost.VirtualKey // Name and Active
	StoredID, StoredValue string
}

type desiredRule struct {
	Object string
	Alias  string              // "" for an internal or member rule
	Owner  string              // alias name for member rules; "" otherwise
	Rule   bifrost.RoutingRule // no ID; Priority is assigned by the pass
}

type unavailableMember struct{ Alias, Provider string }

// desiredState is what the engine must hold, built from one store transaction.
type desiredState struct {
	Providers   []desiredProvider // store providers, then internal ones
	VKs         []desiredVK
	Rules       []desiredRule          // internal rules, then alias rules by alias name
	Aliases     []string               // every alias in the store, sorted
	Chains      map[string]alias.Chain // live chains of the spreading aliases with member rules
	Skipped     map[string]error
	Unavailable map[unavailableMember]bool
}

// objects returns every engine_sync object name of the state.
func (d *desiredState) objects() map[string]bool {
	out := map[string]bool{}
	for _, p := range d.Providers {
		out[providerObject(p.Provider.Name)] = true
		for _, k := range p.Keys {
			out[keyObject(k.ID)] = true
		}
	}
	for _, v := range d.VKs {
		out[vkObject(v.ClientKeyID)] = true
	}
	for _, r := range d.Rules {
		out[r.Object] = true
	}
	return out
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// desired builds and validates the engine state for the store as tx sees it. Every provider-level problem is an
// ErrInvalid error. A problem with one alias is an ErrInvalid error when strict; otherwise the alias is left out
// and listed in Skipped, so one bad alias never blocks the rest.
func (r *Reconciler) desired(ctx context.Context, tx *store.Tx, strict bool) (*desiredState, error) {
	providers, err := tx.Providers(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := tx.ProviderKeys(ctx)
	if err != nil {
		return nil, err
	}
	clientKeys, err := tx.ClientKeys(ctx)
	if err != nil {
		return nil, err
	}
	aliases, err := tx.Aliases(ctx)
	if err != nil {
		return nil, err
	}

	d := &desiredState{Skipped: map[string]error{}, Chains: map[string]alias.Chain{}, Unavailable: map[unavailableMember]bool{}}
	reserved := map[string]bool{}
	for _, n := range r.Reserved {
		reserved[n] = true
	}
	internal := map[string]bool{}
	keyed := map[string]bool{} // providers with at least one key: the engine accepts only those as a fallback
	keyIDs := map[string]bool{}
	for _, ip := range r.Internal {
		internal[ip.Provider.Name] = true
		keyed[ip.Provider.Name] = len(ip.Keys) > 0
		for _, k := range ip.Keys {
			keyIDs[k.ID] = true
		}
	}

	byName := map[string]int{}
	for _, p := range providers {
		bp, err := r.engineProvider(p, reserved, internal)
		if err != nil {
			return nil, err
		}
		byName[p.Name] = len(d.Providers)
		d.Providers = append(d.Providers, desiredProvider{Provider: bp})
	}
	keysByProvider := map[string][]store.ProviderKey{}
	for _, k := range keys {
		if strings.HasPrefix(k.Secret, "env.") || strings.HasPrefix(k.Secret, "vault.") || k.Secret == "" {
			return nil, invalid("provider %q key %q: the value must not be empty or start with \"env.\" or \"vault.\"", k.Provider, k.Name)
		}
		if keyIDs[k.ID] {
			return nil, invalid("provider key id %q is taken by an internal provider", k.ID)
		}
		keysByProvider[k.Provider] = append(keysByProvider[k.Provider], k)
	}
	for i, p := range providers {
		pKeys := keysByProvider[p.Name]
		if len(pKeys) == 0 {
			continue
		}
		weights := KeyWeights(p.KeyStrategy, pKeys)
		var keyModels []string
		if p.Kind == store.KindSoniox {
			keyModels = slices.Clone(sonioxKeyModels)
		}
		for _, k := range pKeys {
			live := k.Enabled && k.DisabledReason == "" && (r.KeyLive == nil || r.KeyLive(k.ID))
			// The key id is both the engine key's id and its name: the engine wants both unique across providers.
			d.Providers[i].Keys = append(d.Providers[i].Keys, bifrost.Key{
				ID:      k.ID,
				Name:    k.ID,
				Value:   k.Secret,
				Models:  slices.Clone(keyModels),
				Weight:  weights[k.ID],
				Enabled: live,
			})
		}
		keyed[p.Name] = true
	}
	for _, ip := range r.Internal {
		d.Providers = append(d.Providers, desiredProvider{Provider: ip.Provider, Keys: slices.Clone(ip.Keys)})
	}

	for _, ck := range clientKeys {
		d.VKs = append(d.VKs, desiredVK{
			ClientKeyID: ck.ID,
			VK:          bifrost.VirtualKey{Name: VirtualKeyName(ck.ID), Active: ck.Enabled},
			StoredID:    ck.VKID, StoredValue: ck.VKValue,
		})
	}

	for _, ir := range r.InternalRules {
		ir.ID = ""
		d.Rules = append(d.Rules, desiredRule{Object: internalRuleObject(ir.Name), Rule: ir})
	}

	isTarget := func(name string) bool {
		_, inStore := byName[name]
		return inStore || internal[name] || reserved[name]
	}
	// The engine accepts a fallback only on a provider it has initialised, which takes a key. A reserved provider is
	// left to plan 03, which maps it to the OAuth engine's provider.
	fallbackOK := func(name string) bool {
		if _, inStore := byName[name]; inStore || internal[name] {
			return keyed[name]
		}
		return true
	}
	for name := range aliases {
		d.Aliases = append(d.Aliases, name)
	}
	slices.Sort(d.Aliases)
	for _, name := range d.Aliases {
		rules, chain, err := r.aliasRules(d, aliases, name, isTarget, fallbackOK, reserved)
		if err != nil {
			if strict {
				return nil, err
			}
			d.Skipped[name] = err
			continue
		}
		d.Rules = append(d.Rules, rules...)
		if chain != nil {
			d.Chains[name] = *chain
		}
	}
	return d, nil
}

// engineProvider validates a store provider and maps it to the front door's provider.
func (r *Reconciler) engineProvider(p store.Provider, reserved, internal map[string]bool) (bifrost.Provider, error) {
	switch {
	case p.Name == "" || strings.ContainsAny(p.Name, "/ "):
		return bifrost.Provider{}, invalid("provider name %q must be non-empty without \"/\" or spaces", p.Name)
	case p.Name == bifrost.OAuthProvider || strings.HasPrefix(p.Name, "remora-"):
		return bifrost.Provider{}, invalid("provider name %q is reserved for remora", p.Name)
	case reserved[p.Name] || internal[p.Name]:
		return bifrost.Provider{}, invalid("provider name %q is reserved for a subscription provider", p.Name)
	}
	if p.KeyStrategy != "" && !p.KeyStrategy.Valid() {
		return bifrost.Provider{}, invalid("provider %q: unknown key strategy %q", p.Name, p.KeyStrategy)
	}
	bp := bifrost.Provider{Name: p.Name, BaseURL: engineBaseURL(p.BaseURL), AllowPrivateNetwork: p.AllowPrivateNetwork}
	switch p.Kind {
	case store.KindBuiltin:
		if p.Name == SonioxProviderName {
			return bifrost.Provider{}, invalid("provider %q must use the speech adapter", p.Name)
		}
		// The front door keys a standard provider by name, so 0.1 allows one provider per builtin type.
		if !bifrost.IsStandardProvider(p.Type) {
			return bifrost.Provider{}, invalid("provider %q: %q is not a builtin type", p.Name, p.Type)
		}
		if p.Name != p.Type {
			return bifrost.Provider{}, invalid("builtin provider %q must be named like its type %q", p.Name, p.Type)
		}
	case store.KindOpenAICompatible, store.KindTypeSafeCompatible:
		if p.Type != "" {
			return bifrost.Provider{}, invalid("provider %q of kind %s takes no type", p.Name, p.Kind)
		}
		if bifrost.IsStandardProvider(p.Name) {
			return bifrost.Provider{}, invalid("provider %q of kind %s must not take a builtin provider's name", p.Name, p.Kind)
		}
		if p.BaseURL == "" {
			return bifrost.Provider{}, invalid("provider %q of kind %s needs a base URL", p.Name, p.Kind)
		}
		bp.BaseType = "openai"
		if p.Kind == store.KindTypeSafeCompatible {
			bp.BaseType = "typesafe"
		}
	case store.KindSoniox:
		var err error
		bp, err = r.engineSonioxProvider(p)
		if err != nil {
			return bifrost.Provider{}, err
		}
	case store.KindSurplus:
		var err error
		bp, err = r.engineSurplusProvider(p)
		if err != nil {
			return bifrost.Provider{}, err
		}
	default:
		return bifrost.Provider{}, invalid("provider %q: kind %q is not supported", p.Name, p.Kind)
	}
	bp.KeySelection = EngineKeySelection(p.KeyStrategy)
	return bp, nil
}

// engineSurplusProvider validates a store provider of kind "surplus" and maps it to a custom OpenAI-compatible
// front-door provider. ZDR and discount floors compose as /zdr/min{N} on the base URL; embeddings and list-models
// bypass the floor via absolute request_path_overrides.
func (r *Reconciler) engineSurplusProvider(p store.Provider) (bifrost.Provider, error) {
	switch {
	case p.Type != "":
		return bifrost.Provider{}, invalid("provider %q of kind %s takes no type", p.Name, p.Kind)
	case p.BaseURL != "":
		return bifrost.Provider{}, invalid("provider %q of kind %s takes no base URL", p.Name, p.Kind)
	case bifrost.IsStandardProvider(p.Name):
		return bifrost.Provider{}, invalid("provider %q of kind %s must not take a builtin provider's name", p.Name, p.Kind)
	case p.MinDiscount != nil && (*p.MinDiscount < 0 || *p.MinDiscount > 100):
		return bifrost.Provider{}, invalid("provider %q: min_discount %d must be between 0 and 100", p.Name, *p.MinDiscount)
	}
	root := strings.TrimRight(r.SurplusBaseURL, "/")
	if root == "" {
		root = surplus.DefaultBaseURL
	}
	zdrPrefix := ""
	if p.ZDR {
		zdrPrefix = "/zdr"
	}
	minPrefix := ""
	if p.MinDiscount != nil && *p.MinDiscount > 0 {
		minPrefix = fmt.Sprintf("/min%d", *p.MinDiscount)
	}
	return bifrost.Provider{
		Name:                p.Name,
		BaseType:            "openai",
		BaseURL:             root + zdrPrefix + minPrefix,
		AllowPrivateNetwork: root != surplus.DefaultBaseURL,
		RequestPathOverrides: map[string]string{
			"embedding":   root + zdrPrefix + "/v1/embeddings",
			"list_models": root + zdrPrefix + "/v1/models",
		},
	}, nil
}

// engineBaseURL maps a provider's base URL to the front door's: the front door appends /v1/<endpoint> itself, while
// providers publish their base URL with the /v1 the OpenAI SDKs expect, so a trailing /v1 is dropped.
func engineBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1")
	u.RawPath = ""
	return strings.TrimRight(u.String(), "/")
}

// aliasRules validates one alias and builds its routing rules: Filter drops cooling or unavailable members after
// validation, then members on a reserved (subscription) provider are mapped by ToEngineTarget. The default rule
// targets the first member and falls back through the rest. A spreading or cost alias with two or more distinct live
// members also gets one rule per member, selected by the proxy's X-Remora-First: for spreading strategies its
// fallbacks are the other members rotated from it; for cost its members are ordered by Rank and each member's
// fallbacks are the remaining members in cost order. Only the default rule carries Alias (owning the stored rule id);
// member rules carry Owner so every rule id maps back to its alias for stats aggregation.
func (r *Reconciler) aliasRules(d *desiredState, all map[string]alias.Alias, name string, isTarget, fallbackOK func(string) bool, reserved map[string]bool) ([]desiredRule, *alias.Chain, error) {
	if err := alias.ValidName(name); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	targets, err := alias.Compile(all, name, r.MaxDepth)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: alias %q: %w", ErrInvalid, name, err)
	}
	for _, t := range targets {
		if !isTarget(t.Provider) {
			return nil, nil, invalid("alias %q: member %s/%s: no provider %q", name, t.Provider, t.Model, t.Provider)
		}
		// The engine refuses a rule whose target or fallback names a provider without a key.
		if !fallbackOK(t.Provider) {
			return nil, nil, invalid("alias %q: member %s/%s: provider %q has no key", name, t.Provider, t.Model, t.Provider)
		}
	}
	if r.Filter != nil && len(targets) > 0 {
		if kept, skipped := r.Filter(slices.Clone(targets)); len(kept) > 0 {
			targets = kept
			for _, provider := range skipped {
				d.Unavailable[unavailableMember{Alias: name, Provider: provider}] = true
			}
		}
	}
	al := all[name]
	var slow []alias.Target
	if al.AttemptTimeoutSeconds > 0 && r.SplitSlow != nil {
		targets, slow = r.SplitSlow(targets, al.AttemptTimeoutSeconds)
	}
	rules, chain := r.chainRules(al, targets, reserved)
	live := rules[0].Rule
	var refs []string // the members with a rule of their own
	if len(rules) > 1 {
		refs = slices.Clone(chain.Members)
	}
	for _, t := range slow {
		ref, n := t.Provider+"/"+t.Model, len(rules)
		refs = append(refs, ref)
		rules = append(rules, desiredRule{Object: ruleObject(name) + "#" + strconv.Itoa(n), Owner: name, Rule: bifrost.RoutingRule{
			Name: MemberRuleName(name, n), CEL: MemberRuleCEL(name, ref),
			Target: engineRoute(t, reserved), Fallbacks: append([]bifrost.Route{live.Target}, live.Fallbacks...),
		}})
	}
	if len(slow) > 0 {
		rules[0].Rule.CEL = DefaultRuleCEL(name, refs)
	}
	for i := range rules {
		rules[i].Rule.AttemptTimeoutMS = al.AttemptTimeoutSeconds * 1000
	}
	return rules, chain, nil
}

func engineRoute(t alias.Target, reserved map[string]bool) bifrost.Route {
	if reserved[t.Provider] || t.Provider == SonioxProviderName {
		t = ToEngineTarget(t)
	}
	return bifrost.Route(t)
}

// chainRules builds the default rule and the member rules of an alias over its live targets.
func (r *Reconciler) chainRules(al alias.Alias, targets []alias.Target, reserved map[string]bool) ([]desiredRule, *alias.Chain) {
	name, st := al.Name, al.Strategy
	if st.MemberRules() {
		// Two member rules with one header value would shadow each other: first occurrence wins.
		seen := map[alias.Target]bool{}
		targets = slices.DeleteFunc(slices.Clone(targets), func(t alias.Target) bool {
			dup := seen[t]
			seen[t] = true
			return dup
		})
	}
	routes := make([]bifrost.Route, len(targets))
	refs := make([]string, len(targets))
	for i, t := range targets {
		refs[i] = t.Provider + "/" + t.Model
		routes[i] = engineRoute(t, reserved)
	}
	if st == alias.StrategyCost {
		var ordered []string
		var prices []int64
		if r.Rank != nil {
			ordered, prices = r.Rank(al, slices.Clone(refs))
		} else {
			ordered = refs
			prices = make([]int64, len(refs))
			for i := range prices {
				prices[i] = -1
			}
		}
		routeByRef := make(map[string]bifrost.Route, len(refs))
		for i, ref := range refs {
			routeByRef[ref] = routes[i]
		}
		rankedRoutes := make([]bifrost.Route, 0, len(ordered))
		rankedRefs := make([]string, 0, len(ordered))
		rankedPrices := make([]int64, 0, len(ordered))
		for i, ref := range ordered {
			rt, ok := routeByRef[ref]
			if !ok {
				continue
			}
			rankedRoutes = append(rankedRoutes, rt)
			rankedRefs = append(rankedRefs, ref)
			if i < len(prices) {
				rankedPrices = append(rankedPrices, prices[i])
			} else {
				rankedPrices = append(rankedPrices, -1)
			}
		}
		if len(rankedRoutes) > 0 {
			routes, refs, prices = rankedRoutes, rankedRefs, rankedPrices
		} else {
			prices = make([]int64, len(refs))
			for i := range prices {
				prices[i] = -1
			}
		}
		def := bifrost.RoutingRule{Name: RuleName(name), CEL: RuleCEL(name), Target: routes[0], Fallbacks: routes[1:]}
		if len(routes) < 2 {
			return []desiredRule{{Object: ruleObject(name), Alias: name, Rule: def}}, &alias.Chain{Strategy: alias.StrategyCost, Members: refs, Prices: prices}
		}
		def.CEL = DefaultRuleCEL(name, refs)
		out := make([]desiredRule, 0, 1+len(routes))
		out = append(out, desiredRule{Object: ruleObject(name), Alias: name, Rule: def})
		for i := range routes {
			fb := make([]bifrost.Route, 0, len(routes)-1)
			fb = append(fb, routes[:i]...)
			fb = append(fb, routes[i+1:]...)
			n := strconv.Itoa(i + 1)
			out = append(out, desiredRule{Object: ruleObject(name) + "#" + n, Owner: name, Rule: bifrost.RoutingRule{
				Name: MemberRuleName(name, i+1), CEL: MemberRuleCEL(name, refs[i]),
				Target: routes[i], Fallbacks: fb,
			}})
		}
		return out, &alias.Chain{Strategy: alias.StrategyCost, Members: refs, Prices: prices}
	}
	def := bifrost.RoutingRule{Name: RuleName(name), CEL: RuleCEL(name), Target: routes[0], Fallbacks: routes[1:]}
	if !st.MemberRules() || len(routes) < 2 {
		return []desiredRule{{Object: ruleObject(name), Alias: name, Rule: def}}, nil
	}
	def.CEL = DefaultRuleCEL(name, refs)
	out := []desiredRule{{Object: ruleObject(name), Alias: name, Rule: def}}
	for i := range routes {
		n := strconv.Itoa(i + 1)
		out = append(out, desiredRule{Object: ruleObject(name) + "#" + n, Owner: name, Rule: bifrost.RoutingRule{
			Name: MemberRuleName(name, i+1), CEL: MemberRuleCEL(name, refs[i]),
			Target: routes[i], Fallbacks: append(slices.Clone(routes[i+1:]), routes[:i]...),
		}})
	}
	return out, &alias.Chain{Strategy: st, Members: refs}
}
