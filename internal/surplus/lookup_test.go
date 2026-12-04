package surplus

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/47vigen/remora/internal/engine/bifrost"
)

func TestLookupParsesShapes(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		want   int64
		wantOK bool
	}{
		{name: "usage int", body: `{"id":"u1","usage":{"buyer_cost_micro":900}}`, want: 900, wantOK: true},
		{name: "usage string", body: `{"usage":{"buyer_cost_micro":"900"}}`, want: 900, wantOK: true},
		{name: "usage zero", body: `{"usage":{"buyer_cost_micro":0}}`, want: 0, wantOK: true},
		{name: "top-level string", body: `{"buyer_cost_micro":"900"}`, want: 900, wantOK: true},
		{name: "top-level int", body: `{"buyer_cost_micro":1234}`, want: 1234, wantOK: true},
		{name: "data int", body: `{"data":{"buyer_cost_micro":450}}`, want: 450, wantOK: true},
		{name: "data string", body: `{"data":{"buyer_cost_micro":"450"}}`, want: 450, wantOK: true},
		{name: "empty object", body: `{}`, wantOK: false},
		{name: "non-numeric string", body: `{"buyer_cost_micro":"x"}`, wantOK: false},
		{name: "negative int", body: `{"buyer_cost_micro":-5}`, wantOK: false},
		{name: "negative string", body: `{"buyer_cost_micro":"-5"}`, wantOK: false},
		{name: "float", body: `{"buyer_cost_micro":1.5}`, wantOK: false},
		{name: "null", body: `{"buyer_cost_micro":null}`, wantOK: false},
		{name: "invalid json", body: `{bad`, wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseLookupCost([]byte(tc.body))
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("parseLookupCost(%s) = (%d, %v), want (%d, %v)", tc.body, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestLookupRateAndQueue(t *testing.T) {
	t.Run("rate limit 4 per second", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var (
				mu    sync.Mutex
				times []time.Time
			)
			c := NewCharges(
				"https://example.invalid",
				func(context.Context, string) (string, error) { return "sk-test", nil },
				func(context.Context, string, float64, string) error { return nil },
				func(string) bool { return true },
				nil,
			)
			c.client = &http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					mu.Lock()
					times = append(times, time.Now())
					mu.Unlock()
					return jsonResp(http.StatusOK, `{"usage":{"buyer_cost_micro":100}}`), nil
				}),
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				c.Run(ctx)
				close(done)
			}()

			for i := range 10 {
				id := "r-" + strconv.Itoa(i)
				c.Seen(id, "sp", "m", "up-"+strconv.Itoa(i), "", nil)
				c.Ended(id, "sp", "m")
				_, _ = c.Actual(bifrost.Log{ID: id, Provider: "sp", Model: "m", SelectedKeyID: "k1", Status: "success"})
			}

			// 2s initial delay + 9*250ms = 4.25s; sleep 6s of virtual time.
			time.Sleep(6 * time.Second)
			synctest.Wait()
			cancel()
			<-done

			mu.Lock()
			defer mu.Unlock()
			if len(times) != 10 {
				t.Fatalf("requests = %d, want 10", len(times))
			}
			// Total span for 10 requests at <= 4/s must be >= 9 * 250ms = 2.25s.
			if span := times[len(times)-1].Sub(times[0]); span < 9*lookupRateInterval {
				t.Fatalf("span for 10 requests = %v, want >= %v", span, 9*lookupRateInterval)
			}
			for i := 1; i < len(times); i++ {
				if gap := times[i].Sub(times[i-1]); gap < lookupRateInterval {
					t.Fatalf("gap[%d] = %v, want >= %v", i, gap, lookupRateInterval)
				}
			}
		})
	})

	t.Run("1025th job dropped and row stays unpriced", func(t *testing.T) {
		var settled atomic.Int32
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(context.Context, string, float64, string) error {
				settled.Add(1)
				return nil
			},
			func(string) bool { return true },
			nil,
		)

		// Do not start Run yet so the 1024-slot queue fills completely.
		for i := range lookupQueueSize + 1 {
			id := fmt.Sprintf("q-%d", i)
			c.Seen(id, "sp", "m", fmt.Sprintf("up-%d", i), "", nil)
			c.Ended(id, "sp", "m")
			_, _ = c.Actual(bifrost.Log{ID: id, Provider: "sp", Model: "m", SelectedKeyID: "k1", Status: "success"})
		}

		if got := len(c.queue); got != lookupQueueSize {
			t.Fatalf("queue len = %d, want %d", got, lookupQueueSize)
		}
		// The 1025th row stays unpriced.
		lastID := fmt.Sprintf("q-%d", lookupQueueSize)
		if _, ok := c.Actual(bifrost.Log{ID: lastID, Provider: "sp", Model: "m", SelectedKeyID: "k1", Status: "success"}); ok {
			t.Fatal("1025th row unexpectedly priced")
		}
		if settled.Load() != 0 {
			t.Fatalf("settled = %d, want 0", settled.Load())
		}
	})
}

func TestLookupUsesRowKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu         sync.Mutex
			gotKeyID   string
			gotAuth    string
			settledUSD float64
		)
		c := NewCharges(
			"https://example.invalid",
			func(_ context.Context, keyID string) (string, error) {
				mu.Lock()
				gotKeyID = keyID
				mu.Unlock()
				if keyID == "key-row-42" {
					return "sk-row-secret-42", nil
				}
				return "sk-wrong", nil
			},
			func(_ context.Context, _ string, usd float64, _ string) error {
				mu.Lock()
				settledUSD = usd
				mu.Unlock()
				return nil
			},
			func(string) bool { return true },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				gotAuth = r.Header.Get("Authorization")
				mu.Unlock()
				return jsonResp(http.StatusOK, `{"usage":{"buyer_cost_micro":500}}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		c.Seen("req-k", "sp", "m", "up-k", "", nil)
		c.Ended("req-k", "sp", "m")
		_, _ = c.Actual(bifrost.Log{ID: "req-k", Provider: "sp", Model: "m", SelectedKeyID: "key-row-42", Status: "success"})

		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		if gotKeyID != "key-row-42" {
			t.Fatalf("secret called with keyID = %q, want key-row-42", gotKeyID)
		}
		if gotAuth != "Bearer sk-row-secret-42" {
			t.Fatalf("Authorization = %q, want Bearer sk-row-secret-42", gotAuth)
		}
		if math.Abs(settledUSD-0.0005) > 1e-12 {
			t.Fatalf("settledUSD = %v, want 0.0005", settledUSD)
		}
	})
}

func TestLookupGivesUpAfterRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu    sync.Mutex
			times []time.Time
		)
		var settled atomic.Int32
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(context.Context, string, float64, string) error {
				settled.Add(1)
				return nil
			},
			func(string) bool { return true },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				mu.Lock()
				times = append(times, time.Now())
				mu.Unlock()
				return jsonResp(http.StatusNotFound, `{"error":"not ready"}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		c.Seen("req-miss", "sp", "m", "up-miss", "", nil)
		c.Ended("req-miss", "sp", "m")
		_, _ = c.Actual(bifrost.Log{ID: "req-miss", Provider: "sp", Model: "m", SelectedKeyID: "k1", Status: "success"})

		// Wait long enough for initial (2s) + retries (10s + 30s + 60s = 102s) + plenty extra to prove no 5th attempt.
		time.Sleep(200 * time.Second)
		synctest.Wait()
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		wantAttempts := 1 + len(defaultLookupRetryDelays)
		if len(times) != wantAttempts {
			t.Fatalf("attempts = %d, want %d (1 initial + %d retries)", len(times), wantAttempts, len(defaultLookupRetryDelays))
		}
		for i, wantDelay := range defaultLookupRetryDelays {
			if gap := times[i+1].Sub(times[i]); gap < wantDelay {
				t.Fatalf("retry %d delay = %v, want >= %v", i+1, gap, wantDelay)
			}
		}
		if settled.Load() != 0 {
			t.Fatalf("settled = %d, want 0", settled.Load())
		}
	})
}

func TestLookupRetriesOrderedByReadyAt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu    sync.Mutex
			order []string
			seenA atomic.Int32
			seenB atomic.Int32
		)
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(context.Context, string, float64, string) error { return nil },
			func(string) bool { return true },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				order = append(order, r.URL.Path)
				mu.Unlock()
				switch r.URL.Path {
				case "/v1/requests/up-a":
					if seenA.Add(1) <= 2 {
						return jsonResp(http.StatusNotFound, `{"error":"pending"}`), nil
					}
					return jsonResp(http.StatusOK, `{"buyer_cost_micro":100}`), nil
				case "/v1/requests/up-b":
					if seenB.Add(1) == 1 {
						return jsonResp(http.StatusNotFound, `{"error":"pending"}`), nil
					}
					return jsonResp(http.StatusOK, `{"buyer_cost_micro":200}`), nil
				default:
					return jsonResp(http.StatusNotFound, `{}`), nil
				}
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		// Job A fails at T+2s (retry at T+12s) and fails again at T+12s (retry at T+42s).
		c.Seen("req-a", "sp", "m", "up-a", "", nil)
		c.Ended("req-a", "sp", "m")
		_, _ = c.Actual(bifrost.Log{ID: "req-a", Provider: "sp", Model: "m", SelectedKeyID: "k1", Status: "success"})

		time.Sleep(13 * time.Second)
		synctest.Wait()

		// Job B arrives at T+13s, fails at T+15s -> retries at T+25s, which must run BEFORE A's T+42s retry.
		c.Seen("req-b", "sp", "m", "up-b", "", nil)
		c.Ended("req-b", "sp", "m")
		_, _ = c.Actual(bifrost.Log{ID: "req-b", Provider: "sp", Model: "m", SelectedKeyID: "k1", Status: "success"})

		time.Sleep(35 * time.Second)
		synctest.Wait()
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		want := []string{
			"/v1/requests/up-a", // T+2s
			"/v1/requests/up-a", // T+12s (retry 1, +10s)
			"/v1/requests/up-b", // T+15s (initial)
			"/v1/requests/up-b", // T+25s (retry 1, +10s — ahead of A's T+42s!)
			"/v1/requests/up-a", // T+42s (retry 2, +30s)
		}
		if len(order) != len(want) {
			t.Fatalf("order = %v, want %v", order, want)
		}
		for i := range want {
			if order[i] != want[i] {
				t.Fatalf("order[%d] = %q, want %q (full: %v)", i, order[i], want[i], order)
			}
		}
	})
}
