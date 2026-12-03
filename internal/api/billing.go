package api

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/engine/cliproxyapi"
	"github.com/47vigen/remora/internal/store"
)

func defaultBillingMode(provider string, kinds map[string]string) gen.BillingMode {
	if isSubscription(provider) {
		return gen.BillingModeSubscription
	}
	if kinds[provider] == string(store.KindSurplus) {
		return gen.BillingModeSurplus
	}
	return gen.BillingModeMetered
}

func (s *Server) knownBillingProviders(ctx context.Context) ([]string, map[string]string, error) {
	ps, err := s.d.Providers.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	kinds := make(map[string]string, len(ps)+len(cliproxyapi.Providers()))
	names := make([]string, 0, len(ps)+len(cliproxyapi.Providers()))
	for _, p := range ps {
		if _, ok := kinds[p.Name]; !ok {
			kinds[p.Name] = p.Kind
			names = append(names, p.Name)
		}
	}
	for _, p := range cliproxyapi.Providers() {
		if _, ok := kinds[p.Name]; !ok {
			kinds[p.Name] = ""
			names = append(names, p.Name)
		}
	}
	slices.Sort(names)
	return names, kinds, nil
}

func (s *Server) billingList(ctx context.Context) (gen.BillingList, error) {
	names, kinds, err := s.knownBillingProviders(ctx)
	if err != nil {
		return gen.BillingList{}, err
	}
	stored, err := s.d.Costs.Billings(ctx)
	if err != nil {
		return gen.BillingList{}, err
	}
	byProvider := make(map[string]store.Billing, len(stored))
	for _, b := range stored {
		byProvider[b.Provider] = b
	}
	items := make([]gen.BillingItem, 0, len(names))
	for _, name := range names {
		defMode := defaultBillingMode(name, kinds)
		item := gen.BillingItem{
			Provider: name,
			Mode:     defMode,
			Default:  true,
		}
		if b, ok := byProvider[name]; ok {
			item.Mode = gen.BillingMode(b.Mode)
			item.MonthlyFeeUsd = b.MonthlyFeeUSD
			item.Default = item.Mode == defMode && item.MonthlyFeeUsd == nil
		}
		items = append(items, item)
	}

	now := s.now().UTC()
	fromDay := time.Date(now.Year(), now.Month()-11, 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	daily, err := s.d.Costs.DailyCosts(ctx, fromDay, "")
	if err != nil {
		return gen.BillingList{}, err
	}
	history := aggregateBillingHistory(daily)
	return gen.BillingList{Items: items, History: history}, nil
}

func aggregateBillingHistory(daily []store.DailyCost) []gen.BillingHistoryItem {
	type key struct {
		month, provider string
	}
	buckets := make(map[key]*gen.BillingHistoryItem)
	for _, d := range daily {
		if len(d.Day) < 7 {
			continue
		}
		k := key{month: d.Day[:7], provider: d.Provider}
		b := buckets[k]
		if b == nil {
			b = &gen.BillingHistoryItem{Month: k.month, Provider: k.provider}
			buckets[k] = b
		}
		b.ActualCostUsd = finite(b.ActualCostUsd + d.ActualUSD)
		b.EquivalentCostUsd = finite(b.EquivalentCostUsd + d.EquivalentUSD)
		b.SavingUsd = finite(b.SavingUsd + d.SavingUSD)
		b.Unpriced.Actual += int(d.UnpricedActual)
		b.Unpriced.Equivalent += int(d.UnpricedEquivalent)
	}
	out := make([]gen.BillingHistoryItem, 0, len(buckets))
	for _, b := range buckets {
		out = append(out, *b)
	}
	slices.SortFunc(out, func(a, b gen.BillingHistoryItem) int {
		return cmp.Or(cmp.Compare(b.Month, a.Month), cmp.Compare(a.Provider, b.Provider))
	})
	return out
}

// GetBilling lists every API and subscription provider's billing mode and the last 12 months of per-request cost history.
func (s *Server) GetBilling(ctx context.Context, _ gen.GetBillingRequestObject) (gen.GetBillingResponseObject, error) {
	if s.d.Costs == nil || s.d.Providers == nil {
		return nil, errNotImplemented
	}
	list, err := s.billingList(ctx)
	if err != nil {
		return nil, err
	}
	return gen.GetBilling200JSONResponse(list), nil
}

// SetBilling replaces stored billing mode and subscription fee overrides, dropping items equal to defaults.
func (s *Server) SetBilling(ctx context.Context, req gen.SetBillingRequestObject) (gen.SetBillingResponseObject, error) {
	if s.d.Costs == nil || s.d.Providers == nil {
		return nil, errNotImplemented
	}
	if req.Body == nil || req.Body.Items == nil {
		return nil, badRequest("items is required")
	}
	_, kinds, err := s.knownBillingProviders(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(req.Body.Items))
	overrides := make([]store.Billing, 0, len(req.Body.Items))
	for _, item := range req.Body.Items {
		kind, known := kinds[item.Provider]
		if !known {
			return nil, badRequest(fmt.Sprintf("provider %q is not a provider or a subscription provider", item.Provider))
		}
		if seen[item.Provider] {
			return nil, badRequest(fmt.Sprintf("provider %q appears twice", item.Provider))
		}
		seen[item.Provider] = true

		switch item.Mode {
		case gen.BillingModeMetered, gen.BillingModeSubscription, gen.BillingModeFree:
		case gen.BillingModeSurplus:
			if kind != string(store.KindSurplus) {
				return nil, badRequest(fmt.Sprintf("mode must be one of metered, subscription, free; got %q", item.Mode))
			}
		default:
			return nil, badRequest(fmt.Sprintf("mode must be one of metered, subscription, free; got %q", item.Mode))
		}
		if item.MonthlyFeeUsd != nil {
			if item.Mode != gen.BillingModeSubscription {
				return nil, badRequest("monthly_fee_usd applies to subscription billing only")
			}
			if math.IsNaN(*item.MonthlyFeeUsd) || math.IsInf(*item.MonthlyFeeUsd, 0) || *item.MonthlyFeeUsd < 0 {
				return nil, badRequest("monthly_fee_usd must be non-negative")
			}
		}
		if item.Mode == defaultBillingMode(item.Provider, kinds) && item.MonthlyFeeUsd == nil {
			continue
		}
		overrides = append(overrides, store.Billing{
			Provider:      item.Provider,
			Mode:          string(item.Mode),
			MonthlyFeeUSD: item.MonthlyFeeUsd,
		})
	}
	if err := s.d.Costs.SetBillings(ctx, overrides); err != nil {
		return nil, err
	}
	if s.d.Pricer != nil {
		if err := s.d.Pricer.Refresh(ctx); err != nil {
			return nil, err
		}
	}
	list, err := s.billingList(ctx)
	if err != nil {
		return nil, err
	}
	return gen.SetBilling200JSONResponse(list), nil
}

// GetPriceOverrides lists all configured model price overrides.
func (s *Server) GetPriceOverrides(ctx context.Context, _ gen.GetPriceOverridesRequestObject) (gen.GetPriceOverridesResponseObject, error) {
	if s.d.Costs == nil {
		return nil, errNotImplemented
	}
	rows, err := s.d.Costs.PriceOverrides(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]gen.PriceOverride, 0, len(rows))
	for _, r := range rows {
		items = append(items, gen.PriceOverride{Provider: r.Provider, Model: r.Model, PriceAs: r.PriceAs})
	}
	return gen.GetPriceOverrides200JSONResponse{Items: items}, nil
}

// SetPriceOverrides replaces all configured model price overrides.
func (s *Server) SetPriceOverrides(ctx context.Context, req gen.SetPriceOverridesRequestObject) (gen.SetPriceOverridesResponseObject, error) {
	if s.d.Costs == nil {
		return nil, errNotImplemented
	}
	if req.Body == nil || req.Body.Items == nil {
		return nil, badRequest("items is required")
	}
	type key struct{ provider, model string }
	seen := make(map[key]bool, len(req.Body.Items))
	rows := make([]store.PriceOverride, 0, len(req.Body.Items))
	for _, item := range req.Body.Items {
		if strings.TrimSpace(item.Provider) == "" {
			return nil, badRequest("provider is required")
		}
		if strings.TrimSpace(item.Model) == "" {
			return nil, badRequest("model is required")
		}
		src, mod, ok := strings.Cut(item.PriceAs, "/")
		if !ok || strings.TrimSpace(src) == "" || strings.TrimSpace(mod) == "" {
			return nil, badRequest(fmt.Sprintf("price_as must be \"<source>/<model>\"; got %q", item.PriceAs))
		}
		k := key{item.Provider, item.Model}
		if seen[k] {
			return nil, badRequest(fmt.Sprintf("duplicate price override for %s/%s", item.Provider, item.Model))
		}
		seen[k] = true
		rows = append(rows, store.PriceOverride{
			Provider: item.Provider,
			Model:    item.Model,
			PriceAs:  item.PriceAs,
		})
	}
	if err := s.d.Costs.SetPriceOverrides(ctx, rows); err != nil {
		return nil, err
	}
	if s.d.Pricer != nil {
		if err := s.d.Pricer.Refresh(ctx); err != nil {
			return nil, err
		}
	}
	stored, err := s.d.Costs.PriceOverrides(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]gen.PriceOverride, 0, len(stored))
	for _, r := range stored {
		items = append(items, gen.PriceOverride{Provider: r.Provider, Model: r.Model, PriceAs: r.PriceAs})
	}
	return gen.SetPriceOverrides200JSONResponse{Items: items}, nil
}
