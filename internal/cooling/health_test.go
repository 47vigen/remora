package cooling

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/engine/bifrost"
)

// feed hands rows to the cooler the way Run does.
type feed struct {
	t  *testing.T
	cl *Cooler
	k  *clock
	n  int
}

func (f *feed) row(l bifrost.Log, details string) {
	f.t.Helper()
	f.n++
	l.ID, l.Provider, l.Model, l.Timestamp = fmt.Sprint(f.n), a.Provider, a.Model, f.k.Now()
	f.cl.handle(context.Background(), l, func(context.Context, string) (bifrost.Log, error) {
		full := l
		full.ErrorDetails = json.RawMessage(details)
		return full, nil
	}, t0)
	f.k.Set(f.k.Now().Add(time.Second))
}

func ms(v float64) *float64 { return &v }

func (f *feed) answer(latencyMS float64) {
	f.row(bifrost.Log{Status: "success", Latency: ms(latencyMS)}, "")
}

func (f *feed) miss() { f.missAt("30s") }

func (f *feed) missAt(limit string) {
	f.row(bifrost.Log{Status: "error"}, `{"status_code":504,"error":{"code":"ttft_timeout",`+
		`"message":"TTFT timeout: stream produced no first token before the deadline of `+limit+`"}}`)
}

func (f *feed) isSlow() bool {
	live, slow := f.cl.SplitSlow([]alias.Target{a, b}, 30)
	return len(slow) == 1 && slow[0] == a && reflect.DeepEqual(live, []alias.Target{b})
}

func newFeed(t *testing.T) (*feed, *applier) {
	cl, k, p := newCooler(t)
	return &feed{t: t, cl: cl, k: k}, p
}

func TestSlowMemberLeavesUnderHalfOnTime(t *testing.T) {
	f, p := newFeed(t)
	for range 4 {
		f.miss()
	}
	if f.isSlow() {
		t.Fatal("slow after 4 attempts, want at least 5")
	}
	f.miss()
	if !f.isSlow() || p.count() != 1 {
		t.Fatalf("not out after 5 misses (recompiled %d times)", p.count())
	}
	if f.cl.HasBreakers() {
		t.Error("missed deadlines tripped the breaker")
	}
	if got := f.cl.Snapshot(); len(got) != 1 || got[0].Target != a || got[0].Reason != SlowReason(30) {
		t.Errorf("Snapshot = %+v", got)
	}
	if live, slow := f.cl.SplitSlow([]alias.Target{a}, 30); len(live) != 1 || slow != nil {
		t.Errorf("a chain of slow members only = %v, %v; want it whole", live, slow)
	}
}

func TestHalfOnTimeStays(t *testing.T) {
	f, _ := newFeed(t)
	for range 20 { // misses alone would trip a count of failures many times over
		f.answer(5_000)
		f.miss()
	}
	if f.isSlow() {
		t.Error("out with half of the attempts on time")
	}
}

func TestAttemptsCountForTenMinutes(t *testing.T) {
	f, _ := newFeed(t)
	for range 4 {
		f.miss()
	}
	f.k.Set(f.k.Now().Add(healthWindow + time.Minute))
	f.miss()
	if f.isSlow() {
		t.Error("old attempts still count")
	}
}

func TestLateAnswerIsNotOnTime(t *testing.T) {
	f, _ := newFeed(t)
	f.miss()
	for range 3 {
		f.answer(80_000) // from a caller without the deadline
	}
	f.miss()
	if !f.isSlow() {
		t.Error("answers later than the deadline kept the member in")
	}
}

func TestOtherErrorsAloneNeverMakeSlow(t *testing.T) {
	f, _ := newFeed(t)
	for range 4 {
		f.row(bifrost.Log{Status: "error"}, `{"status_code":500}`)
	}
	f.k.Set(f.k.Now().Add(breakerWindow))
	for range 4 {
		f.row(bifrost.Log{Status: "error"}, `{"status_code":500}`)
	}
	if f.isSlow() {
		t.Error("slow without one missed deadline")
	}
	f.miss()
	if !f.isSlow() {
		t.Error("errors did not count as not on time")
	}
}

func TestSlowMemberIsRetriedAndReturns(t *testing.T) {
	f, _ := newFeed(t)
	for range 5 {
		f.miss()
	}
	out := f.k.Now()
	due := func() bool {
		got, ok := f.cl.RetrySlow([]alias.Target{b, a}, 30)
		return ok && got == a
	}
	if due() {
		t.Fatal("due at once")
	}
	f.k.Set(out.Add(slowRetry))
	if !due() || due() {
		t.Fatal("want exactly one retry when due")
	}
	f.miss() // doubles the wait
	missed := f.k.Now()
	f.k.Set(missed.Add(slowRetry + 30*time.Second))
	if due() {
		t.Fatal("due before twice the first wait")
	}
	f.k.Set(missed.Add(2 * slowRetry))
	if !due() {
		t.Fatal("not due after twice the first wait")
	}
	f.answer(80_000)
	if !f.isSlow() {
		t.Fatal("a late answer brought the member back")
	}
	f.answer(5_000)
	if f.isSlow() || len(f.cl.Snapshot()) != 0 {
		t.Fatal("an answer on time did not bring the member back")
	}
	f.miss()
	if f.isSlow() {
		t.Error("the old misses still count after the return")
	}
}

func TestAnswerStartedBeforeLeavingDoesNotReturn(t *testing.T) {
	f, _ := newFeed(t)
	started := t0.Add(time.Second)
	for range 5 {
		f.miss()
	}
	err := f.cl.recordAnswer(context.Background(), bifrost.Log{Provider: a.Provider, Model: a.Model, Timestamp: started, Latency: ms(1000)})
	if err != nil || !f.isSlow() {
		t.Errorf("an answer from before brought the member back (err %v)", err)
	}
}

func TestEachDeadlineIsJudgedOnItsOwn(t *testing.T) {
	f, _ := newFeed(t)
	chain := []alias.Target{a, b}
	slowAt := func(seconds int) bool {
		_, slow := f.cl.SplitSlow(chain, seconds)
		return len(slow) == 1
	}
	for range 8 { // 25 s answers: too slow for 10 s, on time for 60 s
		f.missAt("10s")
		f.answer(25_000)
	}
	f.missAt("1m0s")
	if !slowAt(10) || slowAt(60) || slowAt(30) {
		t.Fatalf("slow at 10 s: %v, 30 s: %v, 60 s: %v; want only 10 s", slowAt(10), slowAt(30), slowAt(60))
	}
	for range 12 {
		f.missAt("1m0s")
	}
	if !slowAt(60) {
		t.Fatal("not slow at 60 s after most attempts missed it")
	}
	f.answer(25_000)
	if !slowAt(10) || slowAt(60) {
		t.Errorf("after a 25 s answer: slow at 10 s %v, 60 s %v; want only 10 s", slowAt(10), slowAt(60))
	}
}

func TestSlowMemberReturnsWhenNobodyRetries(t *testing.T) {
	f, _ := newFeed(t)
	for range 5 {
		f.miss()
	}
	f.k.Set(f.k.Now().Add(slowRetry + maxSlowRetry - 5*time.Second))
	if err := f.cl.Expire(context.Background()); err != nil || !f.isSlow() {
		t.Fatalf("back too early (err %v)", err)
	}
	f.k.Set(f.k.Now().Add(5 * time.Second))
	if err := f.cl.Expire(context.Background()); err != nil || f.isSlow() {
		t.Fatalf("still out (err %v)", err)
	}
}
