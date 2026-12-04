// Package surplus polls the Surplus Intelligence market, model list and balance
// on a fixed schedule.
package surplus

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Quote holds the best trusted-seller prices and direct reference prices for
// one model, in micro-USD per 1M tokens (nil = not offered).
type Quote struct {
	Input, Output, CacheRead, CacheWrite                         *int64
	DirectInput, DirectOutput, DirectCacheRead, DirectCacheWrite *int64
	HealthySellers                                               int
	DiscountPct                                                  *float64
	Trend                                                        *Trend
}

// Trend describes the recent change in live discount for a model.
type Trend struct {
	CurrentPct, PreviousPct float64
	Direction               string
}

type directPrices struct {
	input, output, cacheRead, cacheWrite *int64
}

type marketsResponse struct {
	Markets []marketEntry `json:"markets"`
}

type marketEntry struct {
	// Live /api/markets names the model in "model"; "id" is kept as a fallback.
	// Entry-level direct cache rates are absent in /api/markets and come from /v1/models via mergeDirectPrices.
	Model               string           `json:"model"`
	ID                  string           `json:"id"`
	DirectInputPer1M    *int64           `json:"direct_input_per_1m"`
	DirectOutputPer1M   *int64           `json:"direct_output_per_1m"`
	BestLiveDiscountPct *float64         `json:"best_live_discount_pct"`
	DiscountTrend       *trendEntry      `json:"discount_trend"`
	Providers           []marketProvider `json:"providers"`
}

type trendEntry struct {
	CurrentDiscountPct  *float64 `json:"current_discount_pct"`
	PreviousDiscountPct *float64 `json:"previous_discount_pct"`
	Direction           string   `json:"direction"`
}

type marketProvider struct {
	Provider           string `json:"provider"`
	Trusted            bool   `json:"trusted"`
	BestInputPer1M     *int64 `json:"best_input_per_1m"`
	BestOutputPer1M    *int64 `json:"best_output_per_1m"`
	BestCacheRead1M    *int64 `json:"best_cache_read_per_1m"`
	BestCacheWrite1M   *int64 `json:"best_cache_write_per_1m"`
	HealthySellerCount int    `json:"healthy_seller_count"`
}

type modelsResponse struct {
	Data []modelEntry `json:"data"`
}

type modelEntry struct {
	ID      string        `json:"id"`
	Pricing *modelPricing `json:"pricing"`
}

type modelPricing struct {
	Prompt          json.RawMessage `json:"prompt"`
	Completion      json.RawMessage `json:"completion"`
	InputCacheRead  json.RawMessage `json:"input_cache_read"`
	InputCacheWrite json.RawMessage `json:"input_cache_write"`
}

func parseMarkets(body []byte) (map[string]Quote, error) {
	var resp marketsResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("surplus markets: decode: %w", err)
	}
	if resp.Markets == nil {
		return nil, errors.New("surplus markets: missing markets field")
	}
	out := make(map[string]Quote, len(resp.Markets))
	for _, m := range resp.Markets {
		id := m.Model
		if id == "" {
			id = m.ID
		}
		if id == "" {
			continue
		}
		q := Quote{
			DirectInput:  copyInt64Ptr(m.DirectInputPer1M),
			DirectOutput: copyInt64Ptr(m.DirectOutputPer1M),
			DiscountPct:  copyFloat64Ptr(m.BestLiveDiscountPct),
		}
		if m.DiscountTrend != nil && m.DiscountTrend.CurrentDiscountPct != nil && m.DiscountTrend.PreviousDiscountPct != nil {
			q.Trend = &Trend{
				CurrentPct:  *m.DiscountTrend.CurrentDiscountPct,
				PreviousPct: *m.DiscountTrend.PreviousDiscountPct,
				Direction:   m.DiscountTrend.Direction,
			}
		}
		for _, p := range m.Providers {
			if !p.Trusted || p.HealthySellerCount <= 0 {
				continue
			}
			q.HealthySellers += p.HealthySellerCount
			q.Input = minInt64Ptr(q.Input, p.BestInputPer1M)
			q.Output = minInt64Ptr(q.Output, p.BestOutputPer1M)
			q.CacheRead = minInt64Ptr(q.CacheRead, p.BestCacheRead1M)
			q.CacheWrite = minInt64Ptr(q.CacheWrite, p.BestCacheWrite1M)
		}
		out[id] = q
	}
	return out, nil
}

func parseModels(body []byte) ([]string, map[string]directPrices, error) {
	var resp modelsResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, fmt.Errorf("surplus models: decode: %w", err)
	}
	if resp.Data == nil {
		return nil, nil, errors.New("surplus models: missing data field")
	}
	ids := make([]string, 0, len(resp.Data))
	direct := make(map[string]directPrices, len(resp.Data))
	for _, m := range resp.Data {
		if m.ID == "" {
			continue
		}
		ids = append(ids, m.ID)
		if m.Pricing != nil {
			direct[m.ID] = directPrices{
				input:      parseUSDPerTokenToMicroPer1M(m.Pricing.Prompt),
				output:     parseUSDPerTokenToMicroPer1M(m.Pricing.Completion),
				cacheRead:  parseUSDPerTokenToMicroPer1M(m.Pricing.InputCacheRead),
				cacheWrite: parseUSDPerTokenToMicroPer1M(m.Pricing.InputCacheWrite),
			}
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	return ids, direct, nil
}

// mergeDirectPrices returns a copy of raw with Direct* fields overridden by
// non-nil prices from /v1/models when available.
func mergeDirectPrices(raw map[string]Quote, direct map[string]directPrices) map[string]Quote {
	out := make(map[string]Quote, len(raw))
	for id, q := range raw {
		cq := cloneQuote(q)
		if dp, ok := direct[id]; ok {
			if dp.input != nil {
				cq.DirectInput = copyInt64Ptr(dp.input)
			}
			if dp.output != nil {
				cq.DirectOutput = copyInt64Ptr(dp.output)
			}
			if dp.cacheRead != nil {
				cq.DirectCacheRead = copyInt64Ptr(dp.cacheRead)
			}
			if dp.cacheWrite != nil {
				cq.DirectCacheWrite = copyInt64Ptr(dp.cacheWrite)
			}
		}
		out[id] = cq
	}
	return out
}

func cloneQuote(q Quote) Quote {
	out := Quote{
		Input:            copyInt64Ptr(q.Input),
		Output:           copyInt64Ptr(q.Output),
		CacheRead:        copyInt64Ptr(q.CacheRead),
		CacheWrite:       copyInt64Ptr(q.CacheWrite),
		DirectInput:      copyInt64Ptr(q.DirectInput),
		DirectOutput:     copyInt64Ptr(q.DirectOutput),
		DirectCacheRead:  copyInt64Ptr(q.DirectCacheRead),
		DirectCacheWrite: copyInt64Ptr(q.DirectCacheWrite),
		HealthySellers:   q.HealthySellers,
		DiscountPct:      copyFloat64Ptr(q.DiscountPct),
	}
	if q.Trend != nil {
		t := *q.Trend
		out.Trend = &t
	}
	return out
}

func parseUSDPerTokenToMicroPer1M(raw json.RawMessage) *int64 {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s string
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil
		}
	} else {
		s = string(raw)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 9e6 {
		return nil
	}
	micro := int64(math.Round(v * 1e12))
	return &micro
}

func minInt64Ptr(cur, cand *int64) *int64 {
	if cand == nil {
		return cur
	}
	if cur == nil || *cand < *cur {
		v := *cand
		return &v
	}
	return cur
}

func copyInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func copyFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
