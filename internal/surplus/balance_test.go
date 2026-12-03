package surplus

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBalanceCreditCallsOnCredit(t *testing.T) {
	var bal atomic.Value
	bal.Store("0")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/markets":
			_, _ = w.Write([]byte(`{"markets":[]}`))
		case "/v1/payments/balance":
			if r.Header.Get("Authorization") != "Bearer sk-test-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"credit_balance_usdc":"` + bal.Load().(string) + `"}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1"}]}`))
		default:
			http.NotFound(w, r)
		}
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
		return []Account{{Provider: "sp", KeyID: "k1", Secret: "sk-test-secret"}}, nil
	}, nil)

	// "0" -> no OnCredit call
	w.tick(t.Context())
	if len(credits) != 0 {
		t.Fatalf("after balance 0: OnCredit calls = %v, want none", credits)
	}
	b, ok := w.Balance("sp")
	if !ok || b.CreditMicroUSD != 0 || b.Err != "" || b.CheckedAt.IsZero() {
		t.Fatalf("Balance(sp) after 0 = (%+v, %v), want credit=0 no err", b, ok)
	}

	// "1500000" -> one OnCredit call
	bal.Store("1500000")
	w.tick(t.Context())
	if len(credits) != 1 || credits[0] != "sp" {
		t.Fatalf("after balance 1500000: OnCredit calls = %v, want [sp]", credits)
	}
	b, ok = w.Balance("sp")
	if !ok || b.CreditMicroUSD != 1500000 || b.Err != "" {
		t.Fatalf("Balance(sp) after 1500000 = (%+v, %v), want credit=1500000", b, ok)
	}
}

func TestBalanceErrorKeepsLastCreditAndRedactsKey(t *testing.T) {
	const secret = "sk-super-secret-value"
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/markets":
			_, _ = w.Write([]byte(`{"markets":[]}`))
		case "/v1/payments/balance":
			if fail.Load() {
				http.Error(w, "bad", http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(`{"credit_balance_usdc":"2500000"}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1"}]}`))
		}
	}))
	defer srv.Close()

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if fail.Load() && r.URL.Path == "/v1/payments/balance" {
				return nil, errors.New("dial failed with key " + secret)
			}
			return srv.Client().Transport.RoundTrip(r)
		}),
	}

	w := NewWorker(Config{
		BaseURL:  srv.URL,
		Interval: time.Hour,
		Client:   client,
	}, func(context.Context) ([]Account, error) {
		return []Account{{Provider: "sp", KeyID: "k1", Secret: secret}}, nil
	}, nil)

	w.tick(t.Context())
	fail.Store(true)
	w.tick(t.Context())

	b, ok := w.Balance("sp")
	if !ok || b.CreditMicroUSD != 2500000 {
		t.Fatalf("Balance(sp) = (%+v, %v), want previous CreditMicroUSD 2500000 kept", b, ok)
	}
	if b.Err == "" || strings.Contains(b.Err, secret) {
		t.Fatalf("Balance(sp).Err = %q, want non-empty and redacted", b.Err)
	}
}

func TestBalanceCheckedAtBeforeHTTPRequest(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	now := t0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/payments/balance" {
			// Advance clock while the HTTP request is in flight (simulating a 402 arriving mid-request).
			now = t0.Add(10 * time.Second)
			_, _ = w.Write([]byte(`{"credit_balance_usdc":"5000000"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var observedAt time.Time
	var w *Worker
	w = NewWorker(Config{
		BaseURL:  srv.URL,
		Interval: time.Hour,
		Client:   srv.Client(),
		OnCredit: func(_ context.Context, provider string) {
			if b, ok := w.Balance(provider); ok {
				observedAt = b.CheckedAt
			}
		},
	}, func(context.Context) ([]Account, error) {
		return []Account{{Provider: "sp", KeyID: "k1", Secret: "sk-test"}}, nil
	}, nil)
	w.now = func() time.Time { return now }

	w.refreshOneBalance(t.Context(), Account{Provider: "sp", KeyID: "k1", Secret: "sk-test"})
	if !observedAt.Equal(t0) {
		t.Fatalf("CheckedAt = %v, want pre-request timestamp %v", observedAt, t0)
	}
}
