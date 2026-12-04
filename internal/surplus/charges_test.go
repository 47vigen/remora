package surplus

import (
	"context"
	"errors"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/store"
)

func TestChargeBeforeIngest(t *testing.T) {
	var lookups atomic.Int32
	var settles atomic.Int32
	c := NewCharges(
		"https://example.invalid",
		func(context.Context, string) (string, error) { return "sk-test", nil },
		func(context.Context, string, float64, string) error {
			settles.Add(1)
			return nil
		},
		func(p string) bool { return p == "sp" },
		nil,
	)
	c.client = &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			lookups.Add(1)
			return jsonResp(http.StatusOK, `{"usage":{"buyer_cost_micro":999}}`), nil
		}),
	}

	if !c.Wants("sp") || c.Wants("other") {
		t.Fatalf("Wants mismatch: sp=%v other=%v", c.Wants("sp"), c.Wants("other"))
	}

	micro := int64(1500)
	c.Seen("req-1", "sp", "m1", "up-1", "", &micro)
	c.Ended("req-1", "sp", "m1")

	row := bifrost.Log{
		ID:            "req-1",
		Provider:      "sp",
		Model:         "m1",
		SelectedKeyID: "k1",
		Status:        "success",
	}
	usd, ok := c.Actual(row)
	if !ok || math.Abs(usd-0.0015) > 1e-12 {
		t.Fatalf("first Actual = (%v, %v), want (0.0015, true)", usd, ok)
	}
	// Same row delivered again returns the same exact answer.
	usd2, ok2 := c.Actual(row)
	if !ok2 || math.Abs(usd2-0.0015) > 1e-12 {
		t.Fatalf("second Actual = (%v, %v), want (0.0015, true)", usd2, ok2)
	}
	// Explicit zero is preserved as (0, true).
	zero := int64(0)
	c.Seen("req-zero", "sp", "m1", "up-z", "", &zero)
	usdZ, okZ := c.Actual(bifrost.Log{ID: "req-zero", Provider: "sp", Model: "m1", Status: "success"})
	if !okZ || usdZ != 0 {
		t.Fatalf("zero Actual = (%v, %v), want (0, true)", usdZ, okZ)
	}
	// Non-success row returns (0, false).
	if _, ok := c.Actual(bifrost.Log{ID: "req-1", Provider: "sp", Model: "m1", Status: "error"}); ok {
		t.Fatal("error row returned ok=true, want false")
	}
	if lookups.Load() != 0 || settles.Load() != 0 {
		t.Fatalf("expected no lookups or settles, got lookups=%d settles=%d", lookups.Load(), settles.Load())
	}
}

func TestActualIdempotentOnRedelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lookups atomic.Int32
		var settleCalls atomic.Int32
		var gotRowID string
		var gotUSD float64
		var gotState string
		var mu sync.Mutex

		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(_ context.Context, logID string, usd float64, state string) error {
				mu.Lock()
				gotRowID, gotUSD, gotState = logID, usd, state
				mu.Unlock()
				settleCalls.Add(1)
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				lookups.Add(1)
				return jsonResp(http.StatusOK, `{"usage":{"buyer_cost_micro":900}}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		c.Seen("req-1", "sp", "m1", "up-1", "", nil)
		c.Ended("req-1", "sp", "m1")

		row := bifrost.Log{ID: "req-1", Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "success"}
		for i := range 3 {
			if usd, ok := c.Actual(row); ok || usd != 0 {
				t.Fatalf("call %d before settle: got (%v, %v), want (0, false)", i, usd, ok)
			}
		}

		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()

		cancel()
		<-done

		if lookups.Load() != 1 {
			t.Fatalf("lookups = %d, want 1", lookups.Load())
		}
		if settleCalls.Load() != 1 {
			t.Fatalf("settleCalls = %d, want 1", settleCalls.Load())
		}
		mu.Lock()
		if gotRowID != "req-1" || math.Abs(gotUSD-0.0009) > 1e-12 || gotState != "exact" {
			t.Fatalf("settle args = (%q, %v, %q), want (req-1, 0.0009, exact)", gotRowID, gotUSD, gotState)
		}
		mu.Unlock()

		// After settle, re-delivered row returns exact directly.
		usd, ok := c.Actual(row)
		if !ok || math.Abs(usd-0.0009) > 1e-12 {
			t.Fatalf("after settle Actual = (%v, %v), want (0.0009, true)", usd, ok)
		}
	})
}

func TestPendingThenSettleOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lookups atomic.Int32
		type settleCall struct {
			id    string
			usd   float64
			state string
		}
		var (
			mu      sync.Mutex
			settles []settleCall
		)
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(_ context.Context, logID string, usd float64, state string) error {
				mu.Lock()
				settles = append(settles, settleCall{id: logID, usd: usd, state: state})
				mu.Unlock()
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				lookups.Add(1)
				if r.URL.Path != "/v1/requests/up-stream-1" {
					t.Errorf("path = %q, want /v1/requests/up-stream-1", r.URL.Path)
				}
				return jsonResp(http.StatusOK, `{"id":"up-stream-1","usage":{"buyer_cost_micro":900}}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		c.Seen("r-stream", "sp", "m1", "up-stream-1", "", nil)
		c.Ended("r-stream", "sp", "m1")

		// No lookup before the feed delivers the row.
		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		if lookups.Load() != 0 {
			t.Fatalf("lookup ran before row arrived: %d", lookups.Load())
		}

		row := bifrost.Log{ID: "row-1", ParentRequestID: new("r-stream"), Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "success"}
		if _, ok := c.Actual(row); ok {
			t.Fatal("Actual before lookup returned ok=true, want false")
		}

		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		cancel()
		<-done

		if lookups.Load() != 1 {
			t.Fatalf("lookups = %d, want 1", lookups.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(settles) != 1 || settles[0].id != "row-1" || math.Abs(settles[0].usd-0.0009) > 1e-12 || settles[0].state != "exact" {
			t.Fatalf("settles = %+v, want [{row-1 0.0009 exact}]", settles)
		}
	})
}

func TestRowBeforeEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lookups atomic.Int32
		var settled atomic.Int32
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(context.Context, string, float64, string) error {
				settled.Add(1)
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				lookups.Add(1)
				return jsonResp(http.StatusOK, `{"usage":{"buyer_cost_micro":700}}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		c.Seen("req-1", "sp", "m1", "up-1", "", nil)
		row := bifrost.Log{ID: "req-1", Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "success"}
		if _, ok := c.Actual(row); ok {
			t.Fatal("Actual before Ended returned ok=true")
		}

		// Wait past initial delay: Ended has not fired yet, so no job should be queued.
		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		if lookups.Load() != 0 {
			t.Fatalf("lookups before Ended = %d, want 0", lookups.Load())
		}

		// Now Ended fires -> queues exactly one lookup job.
		c.Ended("req-1", "sp", "m1")
		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		cancel()
		<-done

		if lookups.Load() != 1 || settled.Load() != 1 {
			t.Fatalf("after Ended: lookups=%d settled=%d, want 1/1", lookups.Load(), settled.Load())
		}
	})
}

func TestNonStreamMissingHeaderLooksUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lookups atomic.Int32
		var gotUSD float64
		var settled atomic.Int32
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(_ context.Context, _ string, usd float64, _ string) error {
				gotUSD = usd
				settled.Add(1)
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				lookups.Add(1)
				return jsonResp(http.StatusOK, `{"buyer_cost_micro":"1234"}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		// Non-stream response with no x-si-buyer-cost-micro header: Seen(nil), Ended immediately, then row.
		c.Seen("req-ns", "sp", "m1", "up-ns", "", nil)
		c.Ended("req-ns", "sp", "m1")
		if _, ok := c.Actual(bifrost.Log{ID: "req-ns", Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "success"}); ok {
			t.Fatal("Actual before lookup returned ok=true")
		}

		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		cancel()
		<-done

		if lookups.Load() != 1 || settled.Load() != 1 || math.Abs(gotUSD-0.001234) > 1e-12 {
			t.Fatalf("got lookups=%d settled=%d usd=%v, want 1/1/0.001234", lookups.Load(), settled.Load(), gotUSD)
		}
	})
}

func TestActualJoinsFallbackRow(t *testing.T) {
	c := NewCharges(
		"https://example.invalid",
		nil,
		nil,
		func(p string) bool { return p == "sp" },
		nil,
	)
	micro := int64(2500)
	c.Seen("r1", "sp", "m", "up-1", "", &micro)

	// Failed first attempt on another provider must not match.
	firstAttempt := bifrost.Log{
		ID:       "r1",
		Provider: "other",
		Model:    "m",
		Status:   "error",
	}
	if _, ok := c.Actual(firstAttempt); ok {
		t.Fatal("failed first attempt matched Surplus charge")
	}

	// Fallback attempt served by Surplus joins on ParentRequestID == "r1".
	fallbackRow := bifrost.Log{
		ID:              "f1",
		ParentRequestID: new("r1"),
		Provider:        "sp",
		Model:           "m",
		SelectedKeyID:   "k1",
		Status:          "success",
	}
	usd, ok := c.Actual(fallbackRow)
	if !ok || math.Abs(usd-0.0025) > 1e-12 {
		t.Fatalf("fallback Actual = (%v, %v), want (0.0025, true)", usd, ok)
	}

	// Failed attempt on Surplus itself (even same provider/model/parent) must not match.
	failedSurplus := bifrost.Log{
		ID:              "f0",
		ParentRequestID: new("r1"),
		Provider:        "sp",
		Model:           "m",
		Status:          "error",
	}
	if _, ok := c.Actual(failedSurplus); ok {
		t.Fatal("failed Surplus attempt matched charge")
	}
}

func TestActualBeforeSeenInlineSettles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu      sync.Mutex
			settles []struct {
				id    string
				usd   float64
				state string
			}
			lookups atomic.Int32
		)
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(_ context.Context, logID string, usd float64, state string) error {
				mu.Lock()
				settles = append(settles, struct {
					id    string
					usd   float64
					state string
				}{logID, usd, state})
				mu.Unlock()
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				lookups.Add(1)
				return jsonResp(http.StatusOK, `{}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		// Log feed delivers row before proxy response headers call Seen.
		row := bifrost.Log{ID: "row-early", ParentRequestID: new("req-early"), Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "success"}
		if _, ok := c.Actual(row); ok {
			t.Fatal("Actual before Seen returned ok=true, want false")
		}

		// Proxy headers arrive with an inline charge: must settle row-early without an HTTP lookup.
		micro := int64(1500)
		c.Seen("req-early", "sp", "m1", "up-early", "", &micro)
		synctest.Wait()
		cancel()
		<-done

		if lookups.Load() != 0 {
			t.Fatalf("HTTP lookups = %d, want 0 for inline charge", lookups.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(settles) != 1 || settles[0].id != "row-early" || math.Abs(settles[0].usd-0.0015) > 1e-12 || settles[0].state != "exact" {
			t.Fatalf("settles = %+v, want [{row-early 0.0015 exact}]", settles)
		}
	})
}

func TestActualBeforeSeenInlineRetriesOnErrNotFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		c := NewCharges(
			"https://example.invalid",
			nil,
			func(_ context.Context, _ string, _ float64, _ string) error {
				if attempts.Add(1) == 1 {
					return errors.New("not found yet")
				}
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		row := bifrost.Log{ID: "row-retry", Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "success"}
		_, _ = c.Actual(row)
		micro := int64(1500)
		c.Seen("row-retry", "sp", "m1", "up-retry", "", &micro)

		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		cancel()
		<-done

		if got := attempts.Load(); got != 2 {
			t.Fatalf("settle attempts = %d, want 2", got)
		}
	})
}

func TestActualBeforeSeenLookupSettles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu      sync.Mutex
			settles []string
			lookups atomic.Int32
		)
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(_ context.Context, logID string, _ float64, _ string) error {
				mu.Lock()
				settles = append(settles, logID)
				mu.Unlock()
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				lookups.Add(1)
				return jsonResp(http.StatusOK, `{"usage":{"buyer_cost_micro":900}}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		// Log feed arrives before Seen and Ended.
		row := bifrost.Log{ID: "row-stream-early", ParentRequestID: new("req-stream-early"), Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "success"}
		if _, ok := c.Actual(row); ok {
			t.Fatal("Actual before Seen returned ok=true")
		}

		c.Seen("req-stream-early", "sp", "m1", "up-stream-early", "", nil)
		c.Ended("req-stream-early", "sp", "m1")

		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		cancel()
		<-done

		if lookups.Load() != 1 {
			t.Fatalf("lookups = %d, want 1", lookups.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(settles) != 1 || settles[0] != "row-stream-early" {
			t.Fatalf("settles = %v, want [row-stream-early]", settles)
		}
	})
}

func TestChargesCancelledStreamSettles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			lookups atomic.Int32
			mu      sync.Mutex
			settles []struct {
				id    string
				usd   float64
				state string
			}
		)
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(_ context.Context, logID string, usd float64, state string) error {
				mu.Lock()
				settles = append(settles, struct {
					id    string
					usd   float64
					state string
				}{logID, usd, state})
				mu.Unlock()
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				lookups.Add(1)
				if r.URL.Path != "/v1/requests/up-cancel-1" {
					t.Errorf("path = %q, want /v1/requests/up-cancel-1", r.URL.Path)
				}
				return jsonResp(http.StatusOK, `{"usage":{"buyer_cost_micro":1500}}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		c.Seen("req-cancel", "sp", "m1", "up-cancel-1", "", nil)
		c.Ended("req-cancel", "sp", "m1")

		// Error and processing rows must still be rejected without enqueuing lookups.
		c.Seen("req-err", "sp", "m1", "up-err-1", "", nil)
		c.Ended("req-err", "sp", "m1")
		if _, ok := c.Actual(bifrost.Log{ID: "req-err", Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "error"}); ok {
			t.Fatal("error row returned ok=true, want false")
		}
		if _, ok := c.Actual(bifrost.Log{ID: "req-err", Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "processing"}); ok {
			t.Fatal("processing row returned ok=true, want false")
		}

		// Cancelled stream with captured upstreamID must enqueue a lookup and settle exact cost.
		cancelledRow := bifrost.Log{ID: "req-cancel", Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "cancelled"}
		if usd, ok := c.Actual(cancelledRow); ok || usd != 0 {
			t.Fatalf("Actual before lookup = (%v, %v), want (0, false)", usd, ok)
		}

		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		cancel()
		<-done

		if lookups.Load() != 1 {
			t.Fatalf("lookups = %d, want 1", lookups.Load())
		}
		mu.Lock()
		if len(settles) != 1 || settles[0].id != "req-cancel" || math.Abs(settles[0].usd-0.0015) > 1e-12 || settles[0].state != "exact" {
			t.Fatalf("settles = %+v, want [{req-cancel 0.0015 exact}]", settles)
		}
		mu.Unlock()

		usd, ok := c.Actual(cancelledRow)
		if !ok || math.Abs(usd-0.0015) > 1e-12 {
			t.Fatalf("after settle Actual = (%v, %v), want (0.0015, true)", usd, ok)
		}
	})
}

func TestChargesLookupRetriesPendingBodyAndSettleErr(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			lookups      atomic.Int32
			settleCalls  atomic.Int32
			mu           sync.Mutex
			lookupTimes  []time.Time
			settledRowID string
			settledUSD   float64
			settledState string
		)
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(_ context.Context, logID string, usd float64, state string) error {
				if settleCalls.Add(1) == 1 {
					return store.ErrNotFound
				}
				mu.Lock()
				settledRowID, settledUSD, settledState = logID, usd, state
				mu.Unlock()
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				n := lookups.Add(1)
				mu.Lock()
				lookupTimes = append(lookupTimes, time.Now())
				mu.Unlock()
				if n == 1 {
					return jsonResp(http.StatusOK, `{"status":"pending","buyer_cost_micro":null}`), nil
				}
				return jsonResp(http.StatusOK, `{"buyer_cost_micro":1234}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		c.Seen("req-slow", "sp", "m1", "up-slow", "", nil)
		c.Ended("req-slow", "sp", "m1")
		_, _ = c.Actual(bifrost.Log{ID: "req-slow", Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "success"})

		// Initial (2s) + retry 1 (10s) + retry 2 (30s) = 42s; sleep 50s in virtual time.
		time.Sleep(50 * time.Second)
		synctest.Wait()
		cancel()
		<-done

		if got := lookups.Load(); got != 3 {
			t.Fatalf("lookups = %d, want 3", got)
		}
		if got := settleCalls.Load(); got != 2 {
			t.Fatalf("settleCalls = %d, want 2", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if settledRowID != "req-slow" || math.Abs(settledUSD-0.001234) > 1e-12 || settledState != "exact" {
			t.Fatalf("settled = (%q, %v, %q), want (req-slow, 0.001234, exact)", settledRowID, settledUSD, settledState)
		}
		if gap1 := lookupTimes[1].Sub(lookupTimes[0]); gap1 < 10*time.Second {
			t.Fatalf("retry 1 gap = %v, want >= 10s", gap1)
		}
		if gap2 := lookupTimes[2].Sub(lookupTimes[1]); gap2 < 30*time.Second {
			t.Fatalf("retry 2 gap = %v, want >= 30s", gap2)
		}
	})
}

func TestChargesEndedRefreshesTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			lookups    atomic.Int32
			settles    atomic.Int32
			mu         sync.Mutex
			settledUSD float64
		)
		c := NewCharges(
			"https://example.invalid",
			func(context.Context, string) (string, error) { return "sk-test", nil },
			func(_ context.Context, _ string, usd float64, _ string) error {
				mu.Lock()
				settledUSD = usd
				mu.Unlock()
				settles.Add(1)
				return nil
			},
			func(p string) bool { return p == "sp" },
			nil,
		)
		c.client = &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				lookups.Add(1)
				return jsonResp(http.StatusOK, `{"buyer_cost_micro":2100}`), nil
			}),
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			c.Run(ctx)
			close(done)
		}()

		// Stream starts at t0.
		c.Seen("req-long", "sp", "m1", "up-long", "", nil)

		// Stream ends at t0 + 10m (refreshes TTL).
		time.Sleep(10 * time.Minute)
		c.Ended("req-long", "sp", "m1")

		// Log row arrives at t0 + 16m (past original t0 + 15m TTL, within Ended + 15m).
		time.Sleep(6 * time.Minute)
		row := bifrost.Log{ID: "req-long", Provider: "sp", Model: "m1", SelectedKeyID: "k1", Status: "success"}
		if _, ok := c.Actual(row); ok {
			t.Fatal("Actual before lookup returned ok=true")
		}

		time.Sleep(lookupInitialDelay + time.Second)
		synctest.Wait()
		cancel()
		<-done

		if lookups.Load() != 1 || settles.Load() != 1 {
			t.Fatalf("lookups=%d settles=%d, want 1/1", lookups.Load(), settles.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if math.Abs(settledUSD-0.0021) > 1e-12 {
			t.Fatalf("settledUSD = %v, want 0.0021", settledUSD)
		}
	})
}
