package config

import (
	"bytes"
	"cmp"
	"context"
	"slices"

	"go.yaml.in/yaml/v3"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/store"
)

// exportHeader opens every exported document.
const exportHeader = "# remora.yaml, exported by remora. Secrets are env:NAME references: set them in the environment of\n" +
	"# `remora apply`. An unset variable keeps the secret remora already has.\n"

// Marshal writes f as YAML in a stable order: every list sorted by name (provider keys by name within their
// provider); alias members keep their order, which is the fallback order. f itself is not changed.
func Marshal(f File) ([]byte, error) {
	out := normalise(f)
	var buf bytes.Buffer
	buf.WriteString(exportHeader)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// normalise returns f in a stable order: every list sorted by name (provider keys by name within their provider);
// alias members keep their order, which is the fallback order. f itself is not changed.
func normalise(f File) File {
	out := File{Version: 1, AccountStrategies: f.AccountStrategies} // yaml and json sort map keys
	if len(out.AccountStrategies) == 0 {
		out.AccountStrategies = nil
	}
	for _, p := range f.Providers {
		p.Keys = slices.SortedFunc(slices.Values(p.Keys), func(a, b FileSecretKey) int { return cmp.Compare(a.Name, b.Name) })
		out.Providers = append(out.Providers, p)
	}
	slices.SortFunc(out.Providers, func(a, b FileProvider) int { return cmp.Compare(a.Name, b.Name) })
	out.Aliases = slices.SortedFunc(slices.Values(f.Aliases), func(a, b FileAlias) int { return cmp.Compare(a.Name, b.Name) })
	out.Keys = slices.SortedFunc(slices.Values(f.Keys), func(a, b FileKey) int { return cmp.Compare(a.Name, b.Name) })
	if len(f.Billing) > 0 {
		out.Billing = make([]FileBilling, len(f.Billing))
		for i, b := range f.Billing {
			b.MonthlyFeeUSD = cloneFloat(b.MonthlyFeeUSD)
			out.Billing[i] = b
		}
		slices.SortFunc(out.Billing, func(a, b FileBilling) int { return cmp.Compare(a.Provider, b.Provider) })
	}
	if len(f.PriceAs) > 0 {
		out.PriceAs = slices.SortedFunc(slices.Values(f.PriceAs), func(a, b FilePriceAs) int {
			return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model))
		})
	}
	return out
}

// Export returns the store as a document: every provider with its keys as env:NAME references (EnvName), every
// alias, and every client key without its value. A provider whose kind a document cannot hold is left out.
func (s *Service) Export(ctx context.Context) (File, error) {
	f := File{Version: 1, Providers: []FileProvider{}, Aliases: []FileAlias{}, Keys: []FileKey{}}
	var billingByProvider map[string]store.Billing
	var overrides []store.PriceOverride
	if s.b != nil {
		billings, err := s.b.Billings(ctx)
		if err != nil {
			return File{}, err
		}
		billingByProvider = make(map[string]store.Billing, len(billings))
		for _, b := range billings {
			billingByProvider[b.Provider] = b
		}
		overrides, err = s.b.PriceOverrides(ctx)
		if err != nil {
			return File{}, err
		}
	}

	providers, err := s.p.List(ctx)
	if err != nil {
		return File{}, err
	}
	kinds := make(map[string]string, len(providers))
	for _, p := range providers {
		kinds[p.Name] = p.Kind
		if !slices.Contains(providerKinds, p.Kind) {
			continue
		}
		var minDiscount *int
		if p.MinDiscount != nil && *p.MinDiscount > 0 {
			v := *p.MinDiscount
			minDiscount = &v
		}
		fp := FileProvider{
			Name: p.Name, Kind: p.Kind, Type: p.Type, BaseURL: p.BaseURL, AllowPrivateNetwork: p.AllowPrivateNetwork,
			MinDiscount: minDiscount, ZDR: p.ZDR,
			Keys: []FileSecretKey{},
		}
		if st := p.KeyStrategy; st != "" && st != alias.StrategyRandom {
			fp.KeyStrategy = string(st)
		}
		defMode := defaultBillingMode(p.Name, kinds)
		if b, ok := billingByProvider[p.Name]; ok {
			switch {
			case b.Mode == "free" && b.MonthlyFeeUSD == nil:
				fp.Billing = "free"
				delete(billingByProvider, p.Name)
			case b.Mode == "metered" && defMode == "surplus" && b.MonthlyFeeUSD == nil:
				fp.Billing = "metered"
				delete(billingByProvider, p.Name)
			case b.Mode == defMode && b.MonthlyFeeUSD == nil:
				delete(billingByProvider, p.Name)
			}
		}
		for _, k := range p.Keys {
			fp.Keys = append(fp.Keys, FileSecretKey{
				Name:     k.Name,
				Value:    "env:" + EnvName(p.Name, k.Name),
				Priority: cloneInt(k.Priority),
			})
		}
		f.Providers = append(f.Providers, fp)
	}

	aliases, err := s.a.List(ctx)
	if err != nil {
		return File{}, err
	}
	for _, a := range aliases {
		fa := FileAlias{Name: a.Name, Kind: string(a.Kind), Members: make([]string, len(a.Members)), ContextWindow: a.ContextWindow, AttemptTimeoutSeconds: a.AttemptTimeoutSeconds}
		if a.Strategy != alias.StrategyPriority {
			fa.Strategy = string(a.Strategy)
		}
		if a.CostMix != nil {
			mix := *a.CostMix
			fa.CostMix = &mix
		}
		for i, m := range a.Members {
			fa.Members[i] = m.Ref
		}
		if len(a.Capabilities) > 0 {
			fa.Capabilities = slices.Clone(a.Capabilities)
		}
		f.Aliases = append(f.Aliases, fa)
	}

	keys, err := s.k.List(ctx)
	if err != nil {
		return File{}, err
	}
	for _, k := range keys {
		fk := FileKey{Name: k.Name, Allow: slices.Clone(k.Allow)}
		if fk.Allow == nil {
			fk.Allow = []string{}
		}
		if !k.Enabled {
			off := false
			fk.Enabled = &off
		}
		f.Keys = append(f.Keys, fk)
	}

	if s.as != nil {
		strategies, err := s.as.Strategies(ctx)
		if err != nil {
			return File{}, err
		}
		for p, st := range strategies {
			if st == alias.StrategyRoundRobin {
				continue
			}
			if f.AccountStrategies == nil {
				f.AccountStrategies = map[string]string{}
			}
			f.AccountStrategies[p] = string(st)
		}
	}

	for _, b := range billingByProvider {
		if b.Mode == defaultBillingMode(b.Provider, kinds) && b.MonthlyFeeUSD == nil {
			continue
		}
		f.Billing = append(f.Billing, FileBilling{
			Provider:      b.Provider,
			Mode:          b.Mode,
			MonthlyFeeUSD: cloneFloat(b.MonthlyFeeUSD),
		})
	}
	slices.SortFunc(f.Billing, func(a, b FileBilling) int { return cmp.Compare(a.Provider, b.Provider) })

	for _, o := range overrides {
		f.PriceAs = append(f.PriceAs, FilePriceAs{Provider: o.Provider, Model: o.Model, PriceAs: o.PriceAs})
	}
	slices.SortFunc(f.PriceAs, func(a, b FilePriceAs) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model))
	})
	return f, nil
}
