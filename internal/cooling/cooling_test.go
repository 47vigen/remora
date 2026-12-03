package cooling

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
)

var (
	t0 = time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	a  = alias.Target{Provider: "or", Model: "a"}
	b  = alias.Target{Provider: "or", Model: "b"}
	c  = alias.Target{Provider: "or", Model: "c"}
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (k *clock) Now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.now
}

func (k *clock) Set(t time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.now = t
}

type applier struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (p *applier) apply(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.err
}

func (p *applier) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func newCooler(t *testing.T) (*Cooler, *clock, *applier) {
	t.Helper()
	k := &clock{now: t0}
	p := &applier{}
	return New(Config{}, p.apply, k.Now, nil), k, p
}

func ev(target alias.Target, code int, at time.Time) Event {
	return Event{ID: at.String(), At: at, Target: target, StatusCode: code}
}

func TestCoolsOnlyFailingMember(t *testing.T) {
	cl, _, p := newCooler(t)
	if err := cl.Observe(context.Background(), ev(a, 402, t0)); err != nil {
		t.Fatal(err)
	}
	want := []Cooling{{Target: a, Until: t0.Add(5 * time.Minute), Reason: "402"}}
	if got := cl.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Snapshot = %+v, want %+v", got, want)
	}
	if p.count() != 1 {
		t.Fatalf("apply called %d times, want 1", p.count())
	}
	// Another 402 on a member that is already cooling with no later deadline changes nothing.
	if err := cl.Observe(context.Background(), ev(a, 402, t0)); err != nil {
		t.Fatal(err)
	}
	if p.count() != 1 {
		t.Fatalf("apply called again for a member already cooling")
	}
}

func TestRetryAfterHonoured(t *testing.T) {
	cl, k, p := newCooler(t)
	e := ev(a, 402, t0)
	e.RetryAfter = 30 * time.Second
	if err := cl.Observe(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if got := cl.Snapshot(); len(got) != 1 || !got[0].Until.Equal(t0.Add(30*time.Second)) {
		t.Fatalf("Snapshot = %+v", got)
	}
	// A later event with a later deadline extends Until; an earlier one does not shorten it.
	k.Set(t0.Add(10 * time.Second))
	e = ev(a, 429, t0.Add(10*time.Second))
	for range 3 {
		e.RetryAfter = time.Minute
		if err := cl.Observe(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	got := cl.Snapshot()
	if len(got) != 1 || !got[0].Until.Equal(t0.Add(70*time.Second)) || got[0].Reason != "429" {
		t.Fatalf("after extension Snapshot = %+v", got)
	}
	e = ev(a, 402, t0.Add(10*time.Second))
	e.RetryAfter = time.Second
	if err := cl.Observe(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if got := cl.Snapshot(); !got[0].Until.Equal(t0.Add(70 * time.Second)) {
		t.Fatalf("an earlier deadline shortened Until: %+v", got)
	}
	if p.count() != 1 {
		t.Fatalf("apply called %d times; extending a cooling member changes no chain", p.count())
	}
}

func Test429Threshold(t *testing.T) {
	tests := []struct {
		name    string
		offsets []time.Duration
		cooling bool
	}{
		{"two within the window", []time.Duration{0, 10 * time.Second}, false},
		{"three within the window", []time.Duration{0, 20 * time.Second, 59 * time.Second}, true},
		{"three spread over more than the window", []time.Duration{0, 31 * time.Second, 61 * time.Second}, false},
		{"three arriving out of order", []time.Duration{50 * time.Second, 0, 20 * time.Second}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cl, _, p := newCooler(t)
			for _, off := range tt.offsets {
				if err := cl.Observe(context.Background(), ev(a, 429, t0.Add(off))); err != nil {
					t.Fatal(err)
				}
			}
			got := cl.Snapshot()
			if !tt.cooling {
				if len(got) != 0 || p.count() != 0 {
					t.Fatalf("Snapshot = %+v, apply calls %d; want nothing", got, p.count())
				}
				return
			}
			want := []Cooling{{Target: a, Until: t0.Add(5 * time.Minute), Reason: "429"}}
			if !reflect.DeepEqual(got, want) || p.count() != 1 {
				t.Fatalf("Snapshot = %+v, apply calls %d; want %+v once", got, p.count(), want)
			}
		})
	}
}

func TestExpireRestores(t *testing.T) {
	cl, k, p := newCooler(t)
	ctx := context.Background()
	for i := range 3 {
		if err := cl.Observe(ctx, ev(a, 429, t0.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	until := t0.Add(5 * time.Minute)

	k.Set(until.Add(-time.Second))
	if err := cl.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if len(cl.Snapshot()) != 1 || p.count() != 1 {
		t.Fatalf("restored early: %+v, apply calls %d", cl.Snapshot(), p.count())
	}

	k.Set(until.Add(time.Second))
	if err := cl.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if got := cl.Snapshot(); len(got) != 0 {
		t.Fatalf("Snapshot after expiry = %+v", got)
	}
	if p.count() != 2 {
		t.Fatalf("apply calls = %d, want 2", p.count())
	}
	if err := cl.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if p.count() != 2 {
		t.Fatalf("Expire with nothing to restore called apply")
	}

	// The 429 count was reset: two more inside the old window do not cool the member again.
	for i := range 2 {
		if err := cl.Observe(ctx, ev(a, 429, t0.Add(time.Duration(10+i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	if got := cl.Snapshot(); len(got) != 0 {
		t.Fatalf("count not reset on restore: %+v", got)
	}
}

func TestFilterDropsCooling(t *testing.T) {
	cl, _, _ := newCooler(t)
	if err := cl.Observe(context.Background(), ev(b, 402, t0)); err != nil {
		t.Fatal(err)
	}
	if got, want := cl.Filter([]alias.Target{a, b, c}), []alias.Target{a, c}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Filter = %v, want %v", got, want)
	}
}

func TestFilterKeepsChainWhenAllCooling(t *testing.T) {
	cl, _, _ := newCooler(t)
	for _, m := range []alias.Target{a, b} {
		if err := cl.Observe(context.Background(), ev(m, 402, t0)); err != nil {
			t.Fatal(err)
		}
	}
	chain := []alias.Target{a, b}
	if got := cl.Filter(chain); !reflect.DeepEqual(got, chain) {
		t.Fatalf("Filter = %v, want the full chain %v", got, chain)
	}
	if got := cl.Filter(nil); len(got) != 0 {
		t.Fatalf("Filter(nil) = %v", got)
	}
}

func TestIgnoresOtherStatus(t *testing.T) {
	cl, _, p := newCooler(t)
	for i, code := range []int{500, 401, 500, 401, 200, 0} {
		if err := cl.Observe(context.Background(), ev(a, code, t0.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	if got := cl.Snapshot(); len(got) != 0 || p.count() != 0 {
		t.Fatalf("Snapshot = %+v, apply calls %d", got, p.count())
	}
}

func TestApplyFailureKeepsState(t *testing.T) {
	cl, k, p := newCooler(t)
	p.err = errors.New("front door down")
	ctx := context.Background()
	if err := cl.Observe(ctx, ev(a, 402, t0)); !errors.Is(err, p.err) {
		t.Fatalf("Observe = %v, want the apply error", err)
	}
	if got := cl.Snapshot(); len(got) != 1 || got[0].Target != a {
		t.Fatalf("Snapshot = %+v, want a still cooling", got)
	}
	// The next Expire retries the failed apply even though nothing expired.
	p.err = nil
	k.Set(t0.Add(time.Minute))
	if err := cl.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if p.count() != 2 {
		t.Fatalf("apply calls = %d, want a retry", p.count())
	}
	if err := cl.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if p.count() != 2 {
		t.Fatalf("apply retried after it succeeded")
	}
}

func TestSnapshotSortedByUntil(t *testing.T) {
	cl, _, _ := newCooler(t)
	ctx := context.Background()
	for _, x := range []struct {
		target alias.Target
		retry  time.Duration
	}{{a, 3 * time.Minute}, {b, time.Minute}, {c, 2 * time.Minute}} {
		e := ev(x.target, 402, t0)
		e.RetryAfter = x.retry
		if err := cl.Observe(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	var got []alias.Target
	for _, s := range cl.Snapshot() {
		got = append(got, s.Target)
	}
	if want := []alias.Target{b, c, a}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Snapshot order = %v, want %v", got, want)
	}
}

func TestSubscriptionDefaultCooldown(t *testing.T) {
	cases := []struct {
		name         string
		subscription bool
		retryAfter   time.Duration
		want         time.Duration
	}{
		{"subscription without a hint", true, 0, DefaultSubscriptionCooldown},
		{"subscription with a hint", true, 2 * time.Minute, 2 * time.Minute},
		{"API key without a hint", false, 0, DefaultCooldown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl, _, _ := newCooler(t)
			e := ev(a, 402, t0)
			e.Subscription, e.RetryAfter = c.subscription, c.retryAfter
			if err := cl.Observe(context.Background(), e); err != nil {
				t.Fatal(err)
			}
			if got := cl.Snapshot(); len(got) != 1 || !got[0].Until.Equal(t0.Add(c.want)) {
				t.Fatalf("Snapshot = %+v, want until %v", got, t0.Add(c.want))
			}
		})
	}
	if DefaultSubscriptionCooldown != 30*time.Second {
		t.Errorf("DefaultSubscriptionCooldown = %v, want 30s", DefaultSubscriptionCooldown)
	}
}

func TestBreakerHalfOpen(t *testing.T) {
	cl, k, p := newCooler(t)
	ctx := t.Context()
	chain := []alias.Target{a, b}
	for i, code := range []int{503, 504, 502, 500, 503} {
		at := t0.Add(time.Duration(i) * time.Second)
		k.Set(at)
		if err := cl.Observe(ctx, ev(a, code, at)); err != nil {
			t.Fatal(err)
		}
		if i < 4 && len(cl.Snapshot()) != 0 {
			t.Fatal("breaker opened before the fifth failure")
		}
	}
	until := t0.Add(34 * time.Second)
	if got := cl.Snapshot(); len(got) != 1 || got[0].Until != until || p.count() != 1 {
		t.Fatalf("open: snapshot %v, apply calls %d", got, p.count())
	}
	if target, allowed := cl.Admit(chain); target != (alias.Target{}) || !allowed {
		t.Fatalf("open: admitted %v, %v", target, allowed)
	}
	if target, allowed := cl.Admit([]alias.Target{a}); target != (alias.Target{}) || allowed {
		t.Fatalf("only member is open: admitted %v, %v", target, allowed)
	}

	k.Set(until)
	if err := cl.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if got := cl.Filter(chain); !reflect.DeepEqual(got, []alias.Target{b}) {
		t.Fatalf("half-open target restored before probe: %v", got)
	}
	var contenders sync.WaitGroup
	winners := make(chan alias.Target, 16)
	for range 16 {
		contenders.Go(func() {
			if target, _ := cl.Admit(chain); target != (alias.Target{}) {
				winners <- target
			}
		})
	}
	contenders.Wait()
	if len(winners) != 1 || <-winners != a {
		t.Fatal("expected exactly one probe")
	}
	if err := cl.CompleteProbe(ctx, a, 503, 0); err != nil {
		t.Fatal(err)
	}
	until = until.Add(time.Minute)
	if got := cl.Snapshot(); len(got) != 1 || got[0].Until != until || p.count() != 1 {
		t.Fatalf("failed probe: snapshot %v, apply calls %d", got, p.count())
	}
	k.Set(until)
	if target, allowed := cl.Admit(chain); target != a || !allowed {
		t.Fatalf("second probe: admitted %v, %v", target, allowed)
	}
	if err := cl.CompleteProbe(ctx, a, 200, 0); err != nil {
		t.Fatal(err)
	}
	if got := cl.Filter(chain); !reflect.DeepEqual(got, chain) || p.count() != 2 {
		t.Fatalf("successful probe: chain %v, apply calls %d", got, p.count())
	}
}

func TestBreakerWindow(t *testing.T) {
	cl, _, _ := newCooler(t)
	for _, off := range []time.Duration{0, 10, 20, 30, 61} {
		if err := cl.Observe(t.Context(), ev(a, 503, t0.Add(off*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	if got := cl.Snapshot(); len(got) != 0 {
		t.Fatalf("five failures outside one window opened the breaker: %v", got)
	}
}

func TestRetryAfterCapped(t *testing.T) {
	cl, _, _ := newCooler(t)
	e := ev(a, 402, t0)
	e.RetryAfter = 30 * 24 * time.Hour
	if err := cl.Observe(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	if got := cl.Snapshot(); len(got) != 1 || got[0].Until != t0.Add(24*time.Hour) {
		t.Fatalf("snapshot %v, want a 24h cooldown", got)
	}
}

type memStorage struct {
	mu   sync.Mutex
	rows []Cooling
}

func (m *memStorage) LoadCooling(_ context.Context, now time.Time) ([]Cooling, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Cooling
	for _, r := range m.rows {
		if r.Backoff > 0 || r.Until.After(now) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *memStorage) SaveCooling(_ context.Context, rows []Cooling) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows = append([]Cooling(nil), rows...)
	return nil
}

func TestObserveSurplus503CoolsAtOnce(t *testing.T) {
	ctx := t.Context()
	spA := alias.Target{Provider: "sp", Model: "a"}
	spB := alias.Target{Provider: "sp", Model: "b"}

	for _, tc := range []struct {
		name       string
		status     int
		errCode    string
		retryAfter time.Duration
		wantDur    time.Duration
	}{
		{name: "503 no_healthy_sellers default 60s", status: 503, errCode: "no_healthy_sellers", wantDur: 60 * time.Second},
		{name: "503 no_healthy_sellers retry 20s", status: 503, errCode: "no_healthy_sellers", retryAfter: 20 * time.Second, wantDur: 20 * time.Second},
		{name: "503 minimum_discount_supply_cooldown", status: 503, errCode: "minimum_discount_supply_cooldown", retryAfter: 25 * time.Second, wantDur: 25 * time.Second},
		{name: "503 no_healthy_trusted_sellers", status: 503, errCode: "no_healthy_trusted_sellers", wantDur: 60 * time.Second},
		{name: "404 minimum_discount_not_met default 60s", status: 404, errCode: "minimum_discount_not_met", wantDur: 60 * time.Second},
		{name: "404 minimum_discount_not_met retry 15s", status: 404, errCode: "minimum_discount_not_met", retryAfter: 15 * time.Second, wantDur: 15 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl, k, p := newCooler(t)
			e := Event{
				ID: "e1", At: t0, Target: spA,
				StatusCode: tc.status, ErrorCode: tc.errCode, RetryAfter: tc.retryAfter,
			}
			if err := cl.Observe(ctx, e); err != nil {
				t.Fatal(err)
			}
			got := cl.Snapshot()
			if len(got) != 1 || got[0].Target != spA || !got[0].Until.Equal(t0.Add(tc.wantDur)) || got[0].Backoff != 0 {
				t.Fatalf("Snapshot = %+v, want sp/a until %v with Backoff 0", got, t0.Add(tc.wantDur))
			}
			if cl.HasBreakers() {
				t.Fatal("Surplus market error tripped circuit breaker; want plain timed cooldown")
			}
			if p.count() != 1 {
				t.Fatalf("apply calls = %d, want 1", p.count())
			}
			if f := cl.Filter([]alias.Target{spA, spB}); !reflect.DeepEqual(f, []alias.Target{spB}) {
				t.Fatalf("Filter = %v, want [sp/b]", f)
			}
			// Expires cleanly without needing a probe.
			k.Set(t0.Add(tc.wantDur))
			if err := cl.Expire(ctx); err != nil {
				t.Fatal(err)
			}
			if len(cl.Snapshot()) != 0 {
				t.Fatalf("after expire Snapshot = %+v, want empty", cl.Snapshot())
			}
		})
	}
}

func TestProviderWideCoolingFilter(t *testing.T) {
	ctx := t.Context()
	k := &clock{now: t0}
	p := &applier{}
	cl := New(Config{
		ProviderWide: func(provider string) bool { return provider == "sp" },
	}, p.apply, k.Now, nil)

	spA := alias.Target{Provider: "sp", Model: "a"}
	spB := alias.Target{Provider: "sp", Model: "b"}
	xC := alias.Target{Provider: "x", Model: "c"}

	if err := cl.Observe(ctx, Event{ID: "e1", At: t0, Target: spA, StatusCode: 402, ErrorCode: "insufficient_credit"}); err != nil {
		t.Fatal(err)
	}
	if got := cl.Filter([]alias.Target{spA, spB, xC}); !reflect.DeepEqual(got, []alias.Target{xC}) {
		t.Fatalf("Filter([sp/a, sp/b, x/c]) = %v, want [x/c]", got)
	}
	// All-cooling chain keeps the chain (fallback rule preserved).
	if got := cl.Filter([]alias.Target{spA, spB}); !reflect.DeepEqual(got, []alias.Target{spA, spB}) {
		t.Fatalf("Filter([sp/a, sp/b]) = %v, want [sp/a, sp/b]", got)
	}
}

func TestProviderWideCoolingAdmitAndSnapshot(t *testing.T) {
	ctx := t.Context()
	k := &clock{now: t0}
	p := &applier{}
	cl := New(Config{
		ProviderWide: func(provider string) bool { return provider == "sp" },
	}, p.apply, k.Now, nil)

	spA := alias.Target{Provider: "sp", Model: "a"}
	spB := alias.Target{Provider: "sp", Model: "b"}
	spWild := alias.Target{Provider: "sp", Model: alias.AnyModel}

	if err := cl.Observe(ctx, Event{ID: "e1", At: t0, Target: spA, StatusCode: 402}); err != nil {
		t.Fatal(err)
	}

	want := []Cooling{{Target: spWild, Until: t0.Add(DefaultCooldown), Reason: "402"}}
	if got := cl.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Snapshot = %+v, want %+v", got, want)
	}
	// Credit cooldown retains fallback admission with no probe.
	if probe, allowed := cl.Admit([]alias.Target{spA, spB}); probe != (alias.Target{}) || !allowed {
		t.Fatalf("Admit([sp/a, sp/b]) = (%v, %v), want (zero, true)", probe, allowed)
	}

	// If sp/a also has an expired breaker while sp/* is actively cooling, Admit does not probe sp/a.
	for i := range breakerThreshold {
		at := t0.Add(time.Duration(i) * time.Second)
		k.Set(at)
		if err := cl.Observe(ctx, Event{ID: "b", At: at, Target: spA, StatusCode: 500}); err != nil {
			t.Fatal(err)
		}
	}
	k.Set(t0.Add(2 * time.Minute)) // breaker (34s) expired, sp/* (5m) still active
	if probe, allowed := cl.Admit([]alias.Target{spA}); probe != (alias.Target{}) || allowed {
		t.Fatalf("Admit([sp/a]) during active sp/* = (%v, %v), want (zero, false)", probe, allowed)
	}

	// Once sp/* expires, sp/a can be probed.
	k.Set(t0.Add(DefaultCooldown))
	if err := cl.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if probe, allowed := cl.Admit([]alias.Target{spA}); probe != spA || !allowed {
		t.Fatalf("Admit([sp/a]) after sp/* expired = (%v, %v), want (sp/a, true)", probe, allowed)
	}
}

func TestProviderWideCoolingPersists(t *testing.T) {
	ctx := t.Context()
	k := &clock{now: t0}
	st := &memStorage{}
	cl := New(Config{
		ProviderWide: func(provider string) bool { return provider == "sp" },
	}, nil, k.Now, nil)
	if err := cl.Restore(ctx, st); err != nil {
		t.Fatal(err)
	}

	spA := alias.Target{Provider: "sp", Model: "a"}
	spWild := alias.Target{Provider: "sp", Model: alias.AnyModel}
	if err := cl.Observe(ctx, Event{ID: "e1", At: t0, Target: spA, StatusCode: 402}); err != nil {
		t.Fatal(err)
	}

	// Simulate restart: restore into a new Cooler from the same Storage.
	cl2 := New(Config{
		ProviderWide: func(provider string) bool { return provider == "sp" },
	}, nil, k.Now, nil)
	if err := cl2.Restore(ctx, st); err != nil {
		t.Fatal(err)
	}
	want := []Cooling{{Target: spWild, Until: t0.Add(DefaultCooldown), Reason: "402"}}
	if got := cl2.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("restored Snapshot = %+v, want %+v", got, want)
	}
	if got := cl2.Filter([]alias.Target{spA, {Provider: "x", Model: "c"}}); !reflect.DeepEqual(got, []alias.Target{{Provider: "x", Model: "c"}}) {
		t.Fatalf("restored Filter = %v, want [x/c]", got)
	}
}

func TestProviderWideCoolingLift(t *testing.T) {
	ctx := t.Context()
	k := &clock{now: t0}
	p := &applier{}
	st := &memStorage{}
	cl := New(Config{
		ProviderWide: func(provider string) bool { return provider == "sp" },
	}, p.apply, k.Now, nil)
	if err := cl.Restore(ctx, st); err != nil {
		t.Fatal(err)
	}

	spA := alias.Target{Provider: "sp", Model: "a"}
	spB := alias.Target{Provider: "sp", Model: "b"}
	xC := alias.Target{Provider: "x", Model: "c"}
	spWild := alias.Target{Provider: "sp", Model: alias.AnyModel}

	if err := cl.Observe(ctx, Event{ID: "e1", At: t0, Target: spA, StatusCode: 402}); err != nil {
		t.Fatal(err)
	}
	if p.count() != 1 {
		t.Fatalf("apply after 402 = %d, want 1", p.count())
	}

	// Stale balance read from before the 402 must not lift it.
	if err := cl.Lift(ctx, spWild, t0.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(cl.Snapshot()) != 1 || p.count() != 1 {
		t.Fatalf("stale Lift modified state: snap=%+v apply=%d", cl.Snapshot(), p.count())
	}

	// Fresh balance read after the 402 lifts sp/* and calls apply once.
	if err := cl.Lift(ctx, spWild, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(cl.Snapshot()) != 0 {
		t.Fatalf("after Lift Snapshot = %+v, want empty", cl.Snapshot())
	}
	if p.count() != 2 {
		t.Fatalf("apply after Lift = %d, want 2", p.count())
	}
	if got := cl.Filter([]alias.Target{spA, spB, xC}); !reflect.DeepEqual(got, []alias.Target{spA, spB, xC}) {
		t.Fatalf("Filter after Lift = %v, want full chain", got)
	}
	saved, err := st.LoadCooling(ctx, t0)
	if err != nil || len(saved) != 0 {
		t.Fatalf("persisted rows after Lift = (%+v, %v), want empty", saved, err)
	}

	// Repeating Lift is a no-op.
	if err := cl.Lift(ctx, spWild, t0.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if p.count() != 2 {
		t.Fatalf("apply after repeat Lift = %d, want 2", p.count())
	}
}

func TestNonSurplus402Unchanged(t *testing.T) {
	ctx := t.Context()
	k := &clock{now: t0}
	p := &applier{}
	cl := New(Config{
		ProviderWide: func(provider string) bool { return provider == "sp" },
	}, p.apply, k.Now, nil)

	if err := cl.Observe(ctx, ev(a, 402, t0)); err != nil {
		t.Fatal(err)
	}
	want := []Cooling{{Target: a, Until: t0.Add(DefaultCooldown), Reason: "402"}}
	if got := cl.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Snapshot = %+v, want %+v", got, want)
	}
	// Sibling model b on the same non-Surplus provider is not cooled.
	if got := cl.Filter([]alias.Target{a, b}); !reflect.DeepEqual(got, []alias.Target{b}) {
		t.Fatalf("Filter([or/a, or/b]) = %v, want [or/b]", got)
	}
}

type capturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]slog.Value
}

type logCapture struct {
	mu      sync.Mutex
	records []capturedLog
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]slog.Value, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value
		return true
	})
	c.mu.Lock()
	c.records = append(c.records, capturedLog{level: r.Level, msg: r.Message, attrs: attrs})
	c.mu.Unlock()
	return nil
}

func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(string) slog.Handler      { return c }

func (c *logCapture) coolingLogs() []capturedLog {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []capturedLog
	for _, r := range c.records {
		if r.msg == "alias member cooling" {
			out = append(out, r)
		}
	}
	return out
}

type timedStorage struct {
	memStorage
	k     *clock
	delay time.Duration
}

func (s *timedStorage) SaveCooling(ctx context.Context, rows []Cooling) error {
	s.k.Set(s.k.Now().Add(s.delay))
	return s.memStorage.SaveCooling(ctx, rows)
}

func TestCoolingLineCarriesStageTimes(t *testing.T) {
	ctx := t.Context()
	k := &clock{now: t0}
	logs := &logCapture{}
	st := &timedStorage{k: k, delay: 25 * time.Millisecond}
	apply := func(context.Context) error {
		k.Set(k.Now().Add(300 * time.Millisecond))
		return nil
	}
	cl := New(Config{}, apply, k.Now, slog.New(logs))
	if err := cl.Restore(ctx, st); err != nil {
		t.Fatal(err)
	}

	e := Event{
		ID:         "e1",
		At:         t0.Add(-1500 * time.Millisecond),
		EndedAt:    t0.Add(-1200 * time.Millisecond),
		Seen:       t0,
		DetailDur:  40 * time.Millisecond,
		Target:     a,
		StatusCode: http.StatusPaymentRequired,
	}
	if err := cl.Observe(ctx, e); err != nil {
		t.Fatal(err)
	}

	got := logs.coolingLogs()
	if len(got) != 1 {
		t.Fatalf("cooling log count = %d, want 1 (%+v)", len(got), got)
	}
	rec := got[0]
	if rec.level != slog.LevelInfo {
		t.Errorf("level = %v, want INFO", rec.level)
	}
	if v := rec.attrs["provider"].String(); v != "or" {
		t.Errorf("provider = %q, want or", v)
	}
	if v := rec.attrs["model"].String(); v != "a" {
		t.Errorf("model = %q, want a", v)
	}
	if v := rec.attrs["reason"].String(); v != "402" {
		t.Errorf("reason = %q, want 402", v)
	}
	if v := rec.attrs["until"].Time(); !v.Equal(t0.Add(DefaultCooldown)) {
		t.Errorf("until = %v, want %v", v, t0.Add(DefaultCooldown))
	}
	for name, want := range map[string]int64{
		"ended_ago_ms": 1200,
		"detail_ms":    40,
		"save_ms":      25,
		"apply_ms":     300,
	} {
		val, ok := rec.attrs[name]
		if !ok {
			t.Errorf("missing attr %q in %+v", name, rec.attrs)
			continue
		}
		if val.Int64() != want {
			t.Errorf("%s = %d, want %d", name, val.Int64(), want)
		}
	}

	// A second 402 for the same member (same deadline or extended) changes no chain and logs nothing.
	e2 := e
	e2.ID = "e2"
	e2.RetryAfter = 10 * time.Minute
	if err := cl.Observe(ctx, e2); err != nil {
		t.Fatal(err)
	}
	e3 := e
	e3.ID = "e3"
	if err := cl.Observe(ctx, e3); err != nil {
		t.Fatal(err)
	}
	if got := logs.coolingLogs(); len(got) != 1 {
		t.Fatalf("cooling log count after repeat 402s = %d, want 1", len(got))
	}
}
