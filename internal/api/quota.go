package api

import (
	"context"
	"strconv"

	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/quota"
	"github.com/47vigen/remora/internal/store"
)

func toGenQuota(q store.AccountQuota) *gen.QuotaSnapshot {
	out := &gen.QuotaSnapshot{
		Plan: q.Plan, LimitReached: q.LimitReached, Source: gen.QuotaSnapshotSource(q.Source), CheckedAt: q.CheckedAt,
		Error: q.Error, Windows: make([]gen.QuotaWindow, 0, len(q.Windows)),
	}
	if !q.FetchedAt.IsZero() {
		out.FetchedAt = &q.FetchedAt
	}
	for _, w := range q.Windows {
		out.Windows = append(out.Windows, gen.QuotaWindow{Scope: w.Scope, Window: w.Window, Remaining: w.Remaining, ResetsAt: w.ResetsAt})
	}
	return out
}

// GetQuota returns a page of matching accounts under their full provider summaries.
func (s *Server) GetQuota(ctx context.Context, req gen.GetQuotaRequestObject) (gen.GetQuotaResponseObject, error) {
	if s.d.Quota == nil {
		return nil, errNotImplemented
	}
	views, err := s.d.Quota.Overview(ctx)
	if err != nil {
		return nil, err
	}
	pr := req.Params
	type row struct {
		group   int
		account quota.AccountView
	}
	var rows []row
	items := make([]gen.QuotaProvider, 0, len(views))
	for _, v := range views {
		if pr.Provider != nil && *pr.Provider != v.Provider {
			continue
		}
		for _, a := range v.Accounts {
			plan := ""
			if a.Quota != nil {
				plan = a.Quota.Plan
			}
			if matches(pr.Q, a.Account.Label, strconv.FormatInt(a.Account.ID, 10), plan) {
				rows = append(rows, row{len(items), a})
			}
		}
		items = append(items, gen.QuotaProvider{
			Provider: v.Provider, Supported: v.Supported, Available: v.Available, Exhausted: v.Exhausted,
			Cooling: v.Cooling, SignIn: v.SignIn, Suspended: v.Suspended, NextReset: v.NextReset, Accounts: []gen.QuotaAccount{},
		})
	}
	accounts, total := page(rows, pr.Limit, pr.Offset)
	for _, r := range accounts {
		a := r.account
		qa := gen.QuotaAccount{Account: toGenAccount(toAccount(a.Account))}
		if a.Quota != nil {
			qa.Quota = toGenQuota(*a.Quota)
		}
		items[r.group].Accounts = append(items[r.group].Accounts, qa)
	}
	balances := []gen.QuotaBalance{}
	if s.d.Surplus != nil && s.d.Providers != nil {
		ps, err := s.d.Providers.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			if p.Kind != string(store.KindSurplus) {
				continue
			}
			if pr.Provider != nil && *pr.Provider != p.Name {
				continue
			}
			b, ok := s.d.Surplus.Balance(p.Name)
			if !ok {
				continue
			}
			var errPtr *string
			if b.Err != "" {
				e := b.Err
				errPtr = &e
			}
			balances = append(balances, gen.QuotaBalance{
				Provider:  p.Name,
				CreditUsd: float64(b.CreditMicroUSD) / 1e6,
				CheckedAt: b.CheckedAt,
				Error:     errPtr,
			})
		}
	}
	return gen.GetQuota200JSONResponse{Items: items, Total: total, Balances: balances}, nil
}

// RefreshQuota queues quota checks of one account or one provider.
func (s *Server) RefreshQuota(ctx context.Context, req gen.RefreshQuotaRequestObject) (gen.RefreshQuotaResponseObject, error) {
	if s.d.Quota == nil {
		return nil, errNotImplemented
	}
	if req.Body == nil {
		return nil, quota.ErrRefreshTarget
	}
	if req.Body.Provider != nil && req.Body.AccountId == nil && s.d.Surplus != nil && s.d.Providers != nil {
		if p, err := s.d.Providers.Get(ctx, *req.Body.Provider); err == nil && p.Kind == string(store.KindSurplus) {
			if s.d.Surplus.RefreshBalance(ctx, *req.Body.Provider) {
				return gen.RefreshQuota202JSONResponse{Queued: []string{*req.Body.Provider}, Skipped: []string{}}, nil
			}
			return gen.RefreshQuota202JSONResponse{Queued: []string{}, Skipped: []string{*req.Body.Provider}}, nil
		}
	}
	queued, skipped, err := s.d.Quota.Refresh(ctx, deref(req.Body.AccountId), deref(req.Body.Provider))
	if err != nil {
		return nil, err
	}
	return gen.RefreshQuota202JSONResponse{Queued: append([]string{}, queued...), Skipped: append([]string{}, skipped...)}, nil
}
