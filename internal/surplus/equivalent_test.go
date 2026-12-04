package surplus

import (
	"context"
	"math"
	"net/http"
	"testing"
)

func TestEquivalentDirectPrice(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/markets":
				return jsonResp(http.StatusOK, `{"markets":[
					{"model":"claude-sonnet-4","direct_input_per_1m":9000000,"direct_output_per_1m":99000000,"providers":[]},
					{"model":"market-only","direct_input_per_1m":2000000,"direct_output_per_1m":8000000,"providers":[]},
					{"model":"no-direct","providers":[]}
				]}`), nil
			case "/v1/payments/balance":
				return jsonResp(http.StatusOK, `{"credit_balance_usdc":"5000000"}`), nil
			case "/v1/models":
				return jsonResp(http.StatusOK, `{"object":"list","data":[
					{"id":"claude-sonnet-4","pricing":{"prompt":"0.000003","completion":"0.000015","input_cache_read":"0.0000003"}},
					{"id":"models-only","pricing":{"prompt":"0.000001","completion":"0.000005","input_cache_read":"0.0000002","input_cache_write":"0.00000125"}}
				]}`), nil
			default:
				return jsonResp(http.StatusNotFound, `{}`), nil
			}
		}),
	}

	w := NewWorker(Config{
		BaseURL: "https://example.invalid",
		Client:  client,
	}, func(context.Context) ([]Account, error) {
		return []Account{{Provider: "sp", KeyID: "k1", Secret: "sk-test"}}, nil
	}, nil)
	w.spacing = 0
	w.tick(context.Background())

	eq := NewEquivalent(w)

	// /v1/models pricing overrides market direct_*; missing input_cache_write defaults to input (3.0).
	p, ok := eq.Equivalent("sp", "claude-sonnet-4")
	if !ok {
		t.Fatal("claude-sonnet-4: got ok=false, want true")
	}
	if math.Abs(p.Input-3) > 1e-12 || math.Abs(p.Output-15) > 1e-12 || math.Abs(p.CacheRead-0.3) > 1e-12 || math.Abs(p.CacheWrite-3) > 1e-12 {
		t.Fatalf("claude-sonnet-4 = %+v, want {3 15 0.3 3}", p)
	}

	// Model only in /v1/models with explicit cache_write.
	p2, ok := eq.Equivalent("sp", "models-only")
	if !ok {
		t.Fatal("models-only: got ok=false, want true")
	}
	if math.Abs(p2.Input-1) > 1e-12 || math.Abs(p2.Output-5) > 1e-12 || math.Abs(p2.CacheRead-0.2) > 1e-12 || math.Abs(p2.CacheWrite-1.25) > 1e-12 {
		t.Fatalf("models-only = %+v, want {1 5 0.2 1.25}", p2)
	}

	// Model only in /api/markets uses market direct_* prices; missing cache rates default to input.
	p3, ok := eq.Equivalent("sp", "market-only")
	if !ok {
		t.Fatal("market-only: got ok=false, want true")
	}
	if math.Abs(p3.Input-2) > 1e-12 || math.Abs(p3.Output-8) > 1e-12 || math.Abs(p3.CacheRead-2) > 1e-12 || math.Abs(p3.CacheWrite-2) > 1e-12 {
		t.Fatalf("market-only = %+v, want {2 8 2 2}", p3)
	}

	// Model without direct prices -> ok=false (falls back to catalogue).
	if _, ok := eq.Equivalent("sp", "no-direct"); ok {
		t.Fatal("no-direct: got ok=true, want false")
	}

	// Unknown model -> ok=false.
	if _, ok := eq.Equivalent("sp", "unknown-model"); ok {
		t.Fatal("unknown-model: got ok=true, want false")
	}
}
