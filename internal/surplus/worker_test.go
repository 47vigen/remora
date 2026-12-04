package surplus

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/47vigen/remora/internal/quota"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}
}

func TestWorkerKeepsLastGood(t *testing.T) {
	var stage atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/markets":
			switch stage.Load() {
			case 0:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"markets":[{"model":"m1","direct_input_per_1m":3000000,"providers":[{"provider":"s1","trusted":true,"best_input_per_1m":2100000,"healthy_seller_count":2}]}]}`))
			case 1:
				http.Error(w, "upstream down", http.StatusInternalServerError)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{not-valid-json`))
			}
		case "/v1/payments/balance":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"credit_balance_usdc":"5000000"}`))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1","pricing":{"prompt":"0.000004","input_cache_read":"0.0000004","input_cache_write":"0.000005"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	w := NewWorker(Config{
		BaseURL:  srv.URL,
		Interval: time.Hour,
		Client:   srv.Client(),
	}, func(context.Context) ([]Account, error) {
		return []Account{{Provider: "sp", KeyID: "k1", Secret: "sk-test-1"}}, nil
	}, nil)

	// Good read.
	w.tick(t.Context())
	q, ok := w.Market("m1")
	if !ok {
		t.Fatal("Market(m1) missing after good read")
	}
	assertInt64Ptr(t, "m1.Input", q.Input, 2100000)
	// DirectInput comes from /v1/models ("0.000004" -> 4_000_000) over /api/markets (3_000_000),
	// and direct cache rates come from /v1/models since /api/markets does not carry them.
	assertInt64Ptr(t, "m1.DirectInput", q.DirectInput, 4000000)
	assertInt64Ptr(t, "m1.DirectCacheRead", q.DirectCacheRead, 400000)
	assertInt64Ptr(t, "m1.DirectCacheWrite", q.DirectCacheWrite, 5000000)
	if errMsg := w.LastError(); errMsg != "" {
		t.Fatalf("LastError after good read = %q, want empty", errMsg)
	}
	_, firstAt := w.Markets()

	// 500 error: keeps last good snapshot, sets error.
	stage.Store(1)
	w.tick(t.Context())
	q2, ok := w.Market("m1")
	if !ok {
		t.Fatal("Market(m1) missing after 500")
	}
	assertInt64Ptr(t, "m1.Input after 500", q2.Input, 2100000)
	assertInt64Ptr(t, "m1.DirectInput after 500", q2.DirectInput, 4000000)
	if w.LastError() == "" {
		t.Fatal("LastError after 500 = empty, want non-empty")
	}
	_, atAfter500 := w.Markets()
	if !atAfter500.Equal(firstAt) {
		t.Errorf("fetchedAt changed on failed read: %v -> %v", firstAt, atAfter500)
	}

	// Garbage JSON: keeps last good snapshot, sets error.
	stage.Store(2)
	w.tick(t.Context())
	q3, ok := w.Market("m1")
	if !ok {
		t.Fatal("Market(m1) missing after garbage JSON")
	}
	assertInt64Ptr(t, "m1.Input after garbage", q3.Input, 2100000)
	if w.LastError() == "" {
		t.Fatal("LastError after garbage = empty, want non-empty")
	}
}

func TestWorkerNoProvidersNoReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return jsonResp(http.StatusOK, `{}`), nil
			}),
		}
		var asks atomic.Int32
		w := NewWorker(Config{
			BaseURL:  "https://example.invalid",
			Interval: DefaultInterval,
			Client:   client,
		}, func(context.Context) ([]Account, error) {
			asks.Add(1)
			return nil, nil
		}, nil)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			w.Run(ctx)
			close(done)
		}()

		time.Sleep(2*DefaultInterval + time.Second)
		cancel()
		<-done

		if n := calls.Load(); n != 0 {
			t.Fatalf("HTTP calls with no providers = %d, want 0", n)
		}
		if a := asks.Load(); a < 3 {
			t.Fatalf("provider list checks = %d, want at least 3 across two intervals", a)
		}
		select {
		case <-w.Ready():
			t.Fatal("Ready closed with no providers")
		default:
		}
	})
}

func TestWorkerSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type call struct {
			path string
			auth string
			at   time.Time
		}
		var (
			mu    sync.Mutex
			calls []call
		)
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				calls = append(calls, call{
					path: r.URL.Path,
					auth: r.Header.Get("Authorization"),
					at:   time.Now(),
				})
				mu.Unlock()
				switch r.URL.Path {
				case "/api/markets":
					return jsonResp(http.StatusOK, `{"markets":[{"model":"m1","providers":[{"provider":"s1","trusted":true,"best_input_per_1m":1000,"healthy_seller_count":1}]}]}`), nil
				case "/v1/payments/balance":
					return jsonResp(http.StatusOK, `{"credit_balance_usdc":"5000000"}`), nil
				case "/v1/models":
					return jsonResp(http.StatusOK, `{"object":"list","data":[{"id":"m1"},{"id":"m2"}]}`), nil
				default:
					return jsonResp(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		accts := []Account{
			{Provider: "sp-a", KeyID: "k1", Secret: "sk-a"},
			{Provider: "sp-b", KeyID: "k2", Secret: "sk-b"},
		}
		w := NewWorker(Config{
			BaseURL:  "https://example.invalid",
			Interval: DefaultInterval,
			Client:   client,
		}, func(context.Context) ([]Account, error) {
			return accts, nil
		}, nil)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			w.Run(ctx)
			close(done)
		}()

		// 3 ticks at t=0, t=5m, t=10m (plus spacing inside the 3rd tick).
		time.Sleep(2*DefaultInterval + 10*time.Second)
		cancel()
		<-done

		mu.Lock()
		got := slices.Clone(calls)
		mu.Unlock()

		var marketCalls, balanceCalls, modelCalls int
		var balanceTimes []time.Time
		for _, c := range got {
			switch c.path {
			case "/api/markets":
				marketCalls++
				if c.auth != "" {
					t.Errorf("/api/markets sent Authorization = %q, want empty", c.auth)
				}
			case "/v1/payments/balance":
				balanceCalls++
				balanceTimes = append(balanceTimes, c.at)
			case "/v1/models":
				modelCalls++
				if c.auth != "Bearer sk-a" {
					t.Errorf("/v1/models Authorization = %q, want Bearer sk-a", c.auth)
				}
			default:
				t.Errorf("unexpected path %q", c.path)
			}
		}

		if marketCalls != 3 {
			t.Errorf("marketCalls = %d, want 3", marketCalls)
		}
		if balanceCalls != 3*len(accts) {
			t.Errorf("balanceCalls = %d, want %d", balanceCalls, 3*len(accts))
		}
		if modelCalls != 1 {
			t.Errorf("modelCalls = %d, want 1", modelCalls)
		}
		// Check 2s spacing between providers within each tick.
		for i := 0; i+1 < len(balanceTimes); i += 2 {
			if gap := balanceTimes[i+1].Sub(balanceTimes[i]); gap < quota.Spacing {
				t.Errorf("tick %d balance spacing = %v, want >= %v", i/2, gap, quota.Spacing)
			}
		}
		if models := w.Models(); !slices.Equal(models, []string{"m1", "m2"}) {
			t.Errorf("Models() = %v, want [m1 m2]", models)
		}
	})
}

func TestWorkerReadyAfterFirstGood(t *testing.T) {
	var failMarkets atomic.Bool
	failMarkets.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/markets":
			if failMarkets.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"markets":[{"model":"m1","providers":[{"provider":"s1","trusted":true,"best_input_per_1m":1000,"healthy_seller_count":1}]}]}`))
		case "/v1/payments/balance":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"credit_balance_usdc":"5000000"}`))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	w := NewWorker(Config{
		BaseURL:  srv.URL,
		Interval: 20 * time.Millisecond,
		Client:   srv.Client(),
	}, func(context.Context) ([]Account, error) {
		return []Account{{Provider: "sp", KeyID: "k1", Secret: "sk-1"}}, nil
	}, nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()

	// Let at least one failing tick pass; Ready must still be open.
	time.Sleep(50 * time.Millisecond)
	select {
	case <-w.Ready():
		t.Fatal("Ready closed while /api/markets was failing")
	default:
	}

	failMarkets.Store(false)
	select {
	case <-w.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("Ready did not close after first good /api/markets read")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on cancel")
	}
}

func TestRefreshBalance(t *testing.T) {
	var (
		bal      atomic.Value
		balCalls atomic.Int32
	)
	bal.Store("0")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/payments/balance" {
			http.NotFound(w, r)
			return
		}
		balCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer sk-sp" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"credit_balance_usdc":"` + bal.Load().(string) + `"}`))
	}))
	defer srv.Close()

	var credits []string
	w := NewWorker(Config{
		BaseURL:  srv.URL,
		Interval: time.Hour,
		Client:   srv.Client(),
		OnCredit: func(_ context.Context, provider string) {
			credits = append(credits, provider)
		},
	}, func(context.Context) ([]Account, error) {
		return []Account{{Provider: "sp", KeyID: "k1", Secret: "sk-sp"}}, nil
	}, nil)

	if w.RefreshBalance(t.Context(), "other") {
		t.Fatal("RefreshBalance(other) = true, want false")
	}
	if n := balCalls.Load(); n != 0 {
		t.Fatalf("balance calls for unknown provider = %d, want 0", n)
	}

	if !w.RefreshBalance(t.Context(), "sp") {
		t.Fatal("RefreshBalance(sp) = false, want true")
	}
	if len(credits) != 0 {
		t.Fatalf("after 0 balance: OnCredit calls = %v, want none", credits)
	}
	b, ok := w.Balance("sp")
	if !ok || b.CreditMicroUSD != 0 || b.Err != "" || b.CheckedAt.IsZero() {
		t.Fatalf("Balance(sp) after 0 = (%+v, %v), want 0 no err", b, ok)
	}

	bal.Store("2500000")
	if !w.RefreshBalance(t.Context(), "sp") {
		t.Fatal("RefreshBalance(sp) after top-up = false, want true")
	}
	if !slices.Equal(credits, []string{"sp"}) {
		t.Fatalf("OnCredit calls = %v, want [sp]", credits)
	}
	b, ok = w.Balance("sp")
	if !ok || b.CreditMicroUSD != 2500000 || b.Err != "" {
		t.Fatalf("Balance(sp) after top-up = (%+v, %v), want 2500000 no err", b, ok)
	}
}

func TestWorkerWake(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/markets":
			_, _ = w.Write([]byte(`{"markets":[{"model":"m1","providers":[{"provider":"s1","trusted":true,"best_input_per_1m":1000,"healthy_seller_count":1}]}]}`))
		case "/v1/payments/balance":
			_, _ = w.Write([]byte(`{"credit_balance_usdc":"5000000"}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var enabled atomic.Bool
	w := NewWorker(Config{
		BaseURL:  srv.URL,
		Interval: time.Hour,
		Client:   srv.Client(),
	}, func(context.Context) ([]Account, error) {
		if !enabled.Load() {
			return nil, nil
		}
		return []Account{{Provider: "sp", KeyID: "k1", Secret: "sk-1"}}, nil
	}, nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()

	time.Sleep(30 * time.Millisecond)
	select {
	case <-w.Ready():
		t.Fatal("Ready closed before provider existed")
	default:
	}

	enabled.Store(true)
	w.Wake()
	select {
	case <-w.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("Ready did not close after Wake()")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on cancel")
	}
}

func TestWorkerIsReadyAndOnUpdate(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/markets":
			if fail.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"markets":[{"model":"m1","providers":[{"provider":"s1","trusted":true,"best_input_per_1m":1000,"healthy_seller_count":1}]}]}`))
		case "/v1/payments/balance":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"credit_balance_usdc":"5000000"}`))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	w := NewWorker(Config{
		BaseURL:  srv.URL,
		Interval: time.Hour,
		Client:   srv.Client(),
	}, func(context.Context) ([]Account, error) {
		return []Account{{Provider: "sp", KeyID: "k1", Secret: "sk-1"}}, nil
	}, nil)

	if w.IsReady() {
		t.Fatal("IsReady() = true before first market refresh, want false")
	}

	var updates atomic.Int32
	var sawReadyInCallback atomic.Bool
	w.OnUpdate(nil) // nil callback ignored
	w.OnUpdate(func() {
		// Calling Market and IsReady inside callback proves lock is released first.
		if _, ok := w.Market("m1"); !ok {
			t.Error("Market(m1) missing inside OnUpdate callback")
		}
		if w.IsReady() {
			sawReadyInCallback.Store(true)
		}
		updates.Add(1)
	})

	// Failed read does not mark ready or fire OnUpdate.
	fail.Store(true)
	w.tick(t.Context())
	if w.IsReady() {
		t.Fatal("IsReady() = true after failed refresh, want false")
	}
	if n := updates.Load(); n != 0 {
		t.Fatalf("updates after failed refresh = %d, want 0", n)
	}

	// Successful read marks ready and fires OnUpdate.
	fail.Store(false)
	w.tick(t.Context())
	if !w.IsReady() {
		t.Fatal("IsReady() = false after successful refresh, want true")
	}
	if !sawReadyInCallback.Load() {
		t.Fatal("IsReady() was false inside OnUpdate callback")
	}
	if n := updates.Load(); n != 1 {
		t.Fatalf("updates after first success = %d, want 1", n)
	}

	// Second successful read fires OnUpdate again.
	w.tick(t.Context())
	if n := updates.Load(); n != 2 {
		t.Fatalf("updates after second success = %d, want 2", n)
	}

	// Subsequent failure does not fire OnUpdate; IsReady remains true.
	fail.Store(true)
	w.tick(t.Context())
	if !w.IsReady() {
		t.Fatal("IsReady() = false after later failure, want true")
	}
	if n := updates.Load(); n != 2 {
		t.Fatalf("updates after later failure = %d, want 2", n)
	}
}
