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

func TestLookupGivesUpAfterOneRetry(t *testing.T) {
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

		// Wait long enough for initial (2s) + retry (10s) + plenty extra to prove no 3rd attempt.
		time.Sleep(30 * time.Second)
		synctest.Wait()
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		if len(times) != 2 {
			t.Fatalf("attempts = %d, want 2 (1 initial + 1 retry)", len(times))
		}
		if gap := times[1].Sub(times[0]); gap < lookupRetryDelay {
			t.Fatalf("retry delay = %v, want >= %v", gap, lookupRetryDelay)
		}
		if settled.Load() != 0 {
			t.Fatalf("settled = %d, want 0", settled.Load())
		}
	})
}
