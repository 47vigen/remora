package surplus

import (
	"math"
	"testing"
)

func TestMarketTrustedBest(t *testing.T) {
	body := []byte(`{
		"markets": [
			{
				"model": "m1",
				"best_input_per_1m": 100,
				"best_output_per_1m": 200,
				"best_discount_pct": 70.5,
				"direct_input_per_1m": 3000000,
				"direct_output_per_1m": 15000000,
				"healthy_seller_count": 99,
				"best_live_discount_pct": 70.5,
				"discount_trend": {
					"current_discount_pct": 70.5,
					"previous_discount_pct": 65.0,
					"direction": "deepening",
					"request_count": 42
				},
				"providers": [
					{
						"provider": "seller-trusted-a",
						"trusted": true,
						"best_input_per_1m": 900,
						"best_output_per_1m": 4000,
						"best_cache_read_per_1m": 90,
						"best_discount_pct": 70.0,
						"healthy_seller_count": 2
					},
					{
						"provider": "seller-untrusted",
						"trusted": false,
						"best_input_per_1m": 500,
						"best_output_per_1m": 1000,
						"best_cache_write_per_1m": 10,
						"best_discount_pct": 83.3,
						"healthy_seller_count": 5
					},
					{
						"provider": "seller-trusted-zero",
						"trusted": true,
						"best_input_per_1m": 100,
						"best_output_per_1m": 200,
						"best_discount_pct": 96.7,
						"healthy_seller_count": 0
					},
					{
						"provider": "seller-trusted-b",
						"trusted": true,
						"best_input_per_1m": 1100,
						"best_output_per_1m": 3500,
						"best_cache_write_per_1m": 1200,
						"best_discount_pct": 63.3,
						"healthy_seller_count": 3
					}
				],
				"extra_unknown_field": "ignored"
			},
			{
				"model": "m-none",
				"best_input_per_1m": 400,
				"direct_input_per_1m": 2000000,
				"healthy_seller_count": 4,
				"providers": [
					{
						"provider": "only-untrusted",
						"trusted": false,
						"best_input_per_1m": 400,
						"healthy_seller_count": 4
					},
					{
						"provider": "trusted-empty",
						"trusted": true,
						"best_input_per_1m": 450,
						"healthy_seller_count": 0
					}
				]
			}
		],
		"extra_top_level": 123
	}`)

	quotes, err := parseMarkets(body)
	if err != nil {
		t.Fatalf("parseMarkets: %v", err)
	}
	if len(quotes) != 2 {
		t.Fatalf("len(quotes) = %d, want 2", len(quotes))
	}

	q1, ok := quotes["m1"]
	if !ok {
		t.Fatal("missing m1")
	}
	assertInt64Ptr(t, "m1.Input", q1.Input, 900)
	assertInt64Ptr(t, "m1.Output", q1.Output, 3500)
	assertInt64Ptr(t, "m1.CacheRead", q1.CacheRead, 90)
	assertInt64Ptr(t, "m1.CacheWrite", q1.CacheWrite, 1200)
	assertInt64Ptr(t, "m1.DirectInput", q1.DirectInput, 3000000)
	assertInt64Ptr(t, "m1.DirectOutput", q1.DirectOutput, 15000000)
	if q1.DirectCacheRead != nil || q1.DirectCacheWrite != nil {
		t.Errorf("m1 direct cache = (%v, %v), want nil from /api/markets alone (populated from /v1/models)", q1.DirectCacheRead, q1.DirectCacheWrite)
	}
	if q1.HealthySellers != 5 {
		t.Errorf("m1.HealthySellers = %d, want 5", q1.HealthySellers)
	}
	if q1.DiscountPct == nil || *q1.DiscountPct != 70.5 {
		t.Errorf("m1.DiscountPct = %v, want 70.5", q1.DiscountPct)
	}
	if q1.Trend == nil || q1.Trend.CurrentPct != 70.5 || q1.Trend.PreviousPct != 65.0 || q1.Trend.Direction != "deepening" {
		t.Errorf("m1.Trend = %+v, want {70.5, 65.0, deepening}", q1.Trend)
	}

	qNone, ok := quotes["m-none"]
	if !ok {
		t.Fatal("missing m-none")
	}
	if qNone.Input != nil || qNone.Output != nil || qNone.CacheRead != nil || qNone.CacheWrite != nil {
		t.Errorf("m-none prices = (%v, %v, %v, %v), want all nil", qNone.Input, qNone.Output, qNone.CacheRead, qNone.CacheWrite)
	}
	if qNone.HealthySellers != 0 {
		t.Errorf("m-none.HealthySellers = %d, want 0", qNone.HealthySellers)
	}
	assertInt64Ptr(t, "m-none.DirectInput", qNone.DirectInput, 2000000)
}

func TestMarketMissingDiscountIsNil(t *testing.T) {
	body := []byte(`{
		"markets": [
			{
				"model": "m1",
				"best_trusted_offer_discount_pct": 42.5,
				"providers": [
					{"provider": "seller-a", "trusted": true, "best_input_per_1m": 1000, "healthy_seller_count": 1}
				]
			},
			{
				"model": "m2",
				"best_live_discount_pct": null,
				"best_trusted_offer_discount_pct": 15.0,
				"providers": [
					{"provider": "seller-a", "trusted": true, "best_input_per_1m": 1000, "healthy_seller_count": 1}
				]
			},
			{
				"model": "m3",
				"best_live_discount_pct": 0,
				"providers": [
					{"provider": "seller-a", "trusted": true, "best_input_per_1m": 1000, "healthy_seller_count": 1}
				]
			}
		]
	}`)

	quotes, err := parseMarkets(body)
	if err != nil {
		t.Fatalf("parseMarkets: %v", err)
	}
	if quotes["m1"].DiscountPct != nil {
		t.Errorf("m1.DiscountPct = %v, want nil (must ignore best_trusted_offer_discount_pct)", *quotes["m1"].DiscountPct)
	}
	if quotes["m2"].DiscountPct != nil {
		t.Errorf("m2.DiscountPct = %v, want nil", *quotes["m2"].DiscountPct)
	}
	if quotes["m3"].DiscountPct == nil || *quotes["m3"].DiscountPct != 0 {
		t.Errorf("m3.DiscountPct = %v, want 0", quotes["m3"].DiscountPct)
	}
}

func TestMarketModelFieldOnlyAndNullTrend(t *testing.T) {
	body := []byte(`{
		"markets": [
			{
				"model": "model-only",
				"best_live_discount_pct": 38,
				"direct_input_per_1m": 3000000,
				"direct_output_per_1m": 15000000,
				"discount_trend": {
					"current_discount_pct": null,
					"previous_discount_pct": null,
					"direction": "stable",
					"request_count": 0
				},
				"providers": [
					{"provider": "seller-a", "trusted": true, "best_input_per_1m": 1860000, "best_output_per_1m": 9300000, "healthy_seller_count": 2}
				]
			},
			{
				"model": "prefer-model",
				"id": "ignored-id",
				"providers": []
			},
			{
				"id": "legacy-id-only",
				"providers": []
			},
			{
				"providers": []
			}
		]
	}`)

	quotes, err := parseMarkets(body)
	if err != nil {
		t.Fatalf("parseMarkets: %v", err)
	}
	if len(quotes) != 3 {
		t.Fatalf("len(quotes) = %d, want 3 (got keys %v)", len(quotes), quotes)
	}

	q, ok := quotes["model-only"]
	if !ok {
		t.Fatal("missing model-only entry")
	}
	assertInt64Ptr(t, "model-only.Input", q.Input, 1860000)
	assertInt64Ptr(t, "model-only.Output", q.Output, 9300000)
	assertInt64Ptr(t, "model-only.DirectInput", q.DirectInput, 3000000)
	assertInt64Ptr(t, "model-only.DirectOutput", q.DirectOutput, 15000000)
	if q.DiscountPct == nil || *q.DiscountPct != 38 {
		t.Errorf("model-only.DiscountPct = %v, want 38", q.DiscountPct)
	}
	if q.Trend != nil {
		t.Errorf("model-only.Trend = %+v, want nil when current/previous discount pct are null", q.Trend)
	}
	if _, ok := quotes["prefer-model"]; !ok {
		t.Error("expected model field to take precedence over id")
	}
	if _, ok := quotes["ignored-id"]; ok {
		t.Error("unexpected ignored-id entry when model field is present")
	}
	if _, ok := quotes["legacy-id-only"]; !ok {
		t.Error("expected id fallback when model field is absent")
	}
}

func TestParseModelsDirectPricing(t *testing.T) {
	body := []byte(`{
		"object": "list",
		"data": [
			{
				"id": "z-model",
				"pricing": {
					"prompt": "0.000003",
					"completion": "0.000015",
					"input_cache_read": "0.0000003",
					"input_cache_write": "0.00000375"
				}
			},
			{
				"id": "a-model",
				"pricing": {
					"prompt": "0.000002",
					"completion": "0.00001",
					"input_cache_read": "-1"
				}
			}
		]
	}`)

	ids, direct, err := parseModels(body)
	if err != nil {
		t.Fatalf("parseModels: %v", err)
	}
	if len(ids) != 2 || ids[0] != "a-model" || ids[1] != "z-model" {
		t.Fatalf("ids = %v, want sorted [a-model z-model]", ids)
	}
	dz := direct["z-model"]
	assertInt64Ptr(t, "z.DirectInput", dz.input, 3_000_000)
	assertInt64Ptr(t, "z.DirectOutput", dz.output, 15_000_000)
	assertInt64Ptr(t, "z.DirectCacheRead", dz.cacheRead, 300_000)
	assertInt64Ptr(t, "z.DirectCacheWrite", dz.cacheWrite, 3_750_000)

	da := direct["a-model"]
	assertInt64Ptr(t, "a.DirectInput", da.input, 2_000_000)
	assertInt64Ptr(t, "a.DirectOutput", da.output, 10_000_000)
	if da.cacheRead != nil || da.cacheWrite != nil {
		t.Errorf("a cache prices = (%v, %v), want nil", da.cacheRead, da.cacheWrite)
	}
	if math.Abs(float64(*dz.input)/1e6-3.0) > 1e-9 {
		t.Errorf("DirectInput USD/1M = %v, want 3.0", float64(*dz.input)/1e6)
	}
}

func assertInt64Ptr(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s = nil, want %d", name, want)
		return
	}
	if *got != want {
		t.Errorf("%s = %d, want %d", name, *got, want)
	}
}
