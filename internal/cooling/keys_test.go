package cooling

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/engine/bifrost"
)

type fakeKeyBook struct {
	mu       sync.Mutex
	live     map[string][]string
	disabled []disabledCall
	err      error
}

type disabledCall struct {
	id     string
	reason string
}

func newFakeKeyBook(live map[string][]string) *fakeKeyBook {
	cp := make(map[string][]string, len(live))
	for p, ids := range live {
		cp[p] = slices.Clone(ids)
	}
	return &fakeKeyBook{live: cp}
}

func (f *fakeKeyBook) LiveProviderKeys(_ context.Context, provider string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return slices.Clone(f.live[provider]), nil
}

func (f *fakeKeyBook) DisableProviderKey(_ context.Context, id, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.disabled = append(f.disabled, disabledCall{id: id, reason: reason})
	for p, ids := range f.live {
		f.live[p] = slices.DeleteFunc(ids, func(s string) bool { return s == id })
	}
	return nil
}

func (f *fakeKeyBook) disabledCalls() []disabledCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.disabled)
}

func statusPtr(code int) *int { return &code }

func feedRows(t *testing.T, cl *Cooler, list []bifrost.Log, full map[string]bifrost.Log) {
	t.Helper()
	ch := make(chan bifrost.Log, len(list))
	for _, r := range list {
		ch <- r
	}
	close(ch)
	err := cl.Run(t.Context(), ch, func(_ context.Context, id string) (bifrost.Log, error) {
		l, ok := full[id]
		if !ok {
			return bifrost.Log{}, errors.New("not found")
		}
		return l, nil
	}, time.Hour)
	if !errors.Is(err, ErrFeedClosed) {
		t.Fatalf("Run = %v, want ErrFeedClosed", err)
	}
}

func TestCredentialOnRotatedSuccessDisables(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	at := t0.Add(time.Second)
	listRow := bifrost.Log{
		ID: "r1", Timestamp: at, Provider: "or", Model: "a",
		Status: "success", NumberOfRetries: 1, SelectedKeyID: "k2",
	}
	detailRow := listRow
	detailRow.AttemptTrail = []bifrost.KeyAttempt{
		{KeyID: "k1", FailureClass: "credential", StatusCode: statusPtr(http.StatusUnauthorized)},
		{KeyID: "k2"},
	}

	feedRows(t, cl, []bifrost.Log{listRow}, map[string]bifrost.Log{"r1": detailRow})

	wantDisabled := []disabledCall{{id: "k1", reason: "401 credential rejected"}}
	if got := kb.disabledCalls(); !reflect.DeepEqual(got, wantDisabled) {
		t.Fatalf("disabled = %+v, want %+v", got, wantDisabled)
	}
	if p.count() != 1 {
		t.Fatalf("apply calls = %d, want 1", p.count())
	}
	if got := cl.Snapshot(); len(got) != 0 {
		t.Fatalf("member Snapshot = %+v, want empty", got)
	}
	if got := cl.KeySnapshot(); len(got) != 0 {
		t.Fatalf("KeySnapshot = %+v, want empty (401 disables, does not cool)", got)
	}
}

func Test403CoolsDoesNotDisable(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	at := t0.Add(time.Second)
	listRow := bifrost.Log{
		ID: "r1", Timestamp: at, Provider: "or", Model: "a",
		Status: "success", NumberOfRetries: 1, SelectedKeyID: "k2",
	}
	detailRow := listRow
	detailRow.AttemptTrail = []bifrost.KeyAttempt{
		{KeyID: "k1", FailureClass: "credential", StatusCode: statusPtr(http.StatusForbidden)},
		{KeyID: "k2"},
	}

	feedRows(t, cl, []bifrost.Log{listRow}, map[string]bifrost.Log{"r1": detailRow})

	if cl.KeyLive("k1") {
		t.Fatalf("KeyLive(k1) = true, want false")
	}
	if !cl.KeyLive("k2") {
		t.Fatalf("KeyLive(k2) = false, want true")
	}
	if got := kb.disabledCalls(); len(got) != 0 {
		t.Fatalf("DisableProviderKey called for 403: %+v", got)
	}
	if p.count() != 1 {
		t.Fatalf("apply calls = %d, want 1", p.count())
	}
	wantSnap := []KeyCooling{{KeyID: "k1", Until: t0.Add(DefaultCooldown), Reason: "403"}}
	if got := cl.KeySnapshot(); !reflect.DeepEqual(got, wantSnap) {
		t.Fatalf("KeySnapshot = %+v, want %+v", got, wantSnap)
	}
}

func TestKey429WithRetryAfterCoolsAtOnce(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	at := t0.Add(time.Second)
	listRow := bifrost.Log{
		ID: "r1", Timestamp: at, Provider: "or", Model: "a", Status: "error",
	}
	detailRow := listRow
	detailRow.ErrorDetails = failure(http.StatusTooManyRequests, 6000)
	detailRow.AttemptTrail = []bifrost.KeyAttempt{
		{KeyID: "k1", FailureClass: "rate_limit", StatusCode: statusPtr(http.StatusTooManyRequests), RetryAfterMS: 6000},
	}

	feedRows(t, cl, []bifrost.Log{listRow}, map[string]bifrost.Log{"r1": detailRow})

	if cl.KeyLive("k1") {
		t.Fatalf("KeyLive(k1) = true, want false")
	}
	wantSnap := []KeyCooling{{KeyID: "k1", Until: t0.Add(6 * time.Second), Reason: "429"}}
	if got := cl.KeySnapshot(); !reflect.DeepEqual(got, wantSnap) {
		t.Fatalf("KeySnapshot = %+v, want %+v", got, wantSnap)
	}
	if got := cl.Snapshot(); len(got) != 0 {
		t.Fatalf("member Snapshot = %+v, want empty (absorbed by key)", got)
	}
	if p.count() != 1 {
		t.Fatalf("apply calls = %d, want 1", p.count())
	}

	k.Set(t0.Add(6 * time.Second))
	if err := cl.Expire(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !cl.KeyLive("k1") {
		t.Fatalf("KeyLive(k1) after Expire = false, want true")
	}
	if got := cl.KeySnapshot(); len(got) != 0 {
		t.Fatalf("KeySnapshot after Expire = %+v, want empty", got)
	}
	if p.count() != 2 {
		t.Fatalf("apply calls after Expire = %d, want 2", p.count())
	}
}

func TestKey429ThresholdWithoutHint(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2"}})
	cl := New(Config{Keys: kb, Threshold: 3}, p.apply, k.Now, nil)

	send := func(id string, at time.Time) {
		row := bifrost.Log{
			ID: id, Timestamp: at, Provider: "or", Model: "a", Status: "error",
			ErrorDetails: failure(http.StatusTooManyRequests, 0),
			AttemptTrail: []bifrost.KeyAttempt{
				{KeyID: "k1", FailureClass: "rate_limit", StatusCode: statusPtr(http.StatusTooManyRequests)},
			},
		}
		cl.handle(t.Context(), row, func(context.Context, string) (bifrost.Log, error) { return row, nil }, t0)
	}

	send("r1", t0.Add(1*time.Second))
	send("r2", t0.Add(2*time.Second))
	if !cl.KeyLive("k1") || len(cl.KeySnapshot()) != 0 || p.count() != 0 {
		t.Fatalf("cooled before threshold: live=%v snap=%+v apply=%d", cl.KeyLive("k1"), cl.KeySnapshot(), p.count())
	}
	if len(cl.Snapshot()) != 0 {
		t.Fatalf("member cooled while key absorbed 429s: %+v", cl.Snapshot())
	}

	send("r3", t0.Add(3*time.Second))
	if cl.KeyLive("k1") {
		t.Fatalf("KeyLive(k1) after third 429 = true, want false")
	}
	wantSnap := []KeyCooling{{KeyID: "k1", Until: t0.Add(DefaultCooldown), Reason: "429"}}
	if got := cl.KeySnapshot(); !reflect.DeepEqual(got, wantSnap) {
		t.Fatalf("KeySnapshot = %+v, want %+v", got, wantSnap)
	}
	if p.count() != 1 {
		t.Fatalf("apply calls = %d, want 1", p.count())
	}
	if len(cl.Snapshot()) != 0 {
		t.Fatalf("member Snapshot = %+v, want empty", cl.Snapshot())
	}
}

func TestKeyQuotaCoolsAtOnce(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	at := t0.Add(time.Second)
	listRow := bifrost.Log{
		ID: "r1", Timestamp: at, Provider: "or", Model: "a",
		Status: "success", NumberOfRetries: 1, SelectedKeyID: "k2",
	}
	detailRow := listRow
	detailRow.AttemptTrail = []bifrost.KeyAttempt{
		{KeyID: "k1", FailureClass: "quota", StatusCode: statusPtr(http.StatusPaymentRequired)},
		{KeyID: "k2"},
	}

	feedRows(t, cl, []bifrost.Log{listRow}, map[string]bifrost.Log{"r1": detailRow})

	if cl.KeyLive("k1") {
		t.Fatalf("KeyLive(k1) = true, want false")
	}
	wantSnap := []KeyCooling{{KeyID: "k1", Until: t0.Add(DefaultCooldown), Reason: "402"}}
	if got := cl.KeySnapshot(); !reflect.DeepEqual(got, wantSnap) {
		t.Fatalf("KeySnapshot = %+v, want %+v", got, wantSnap)
	}
	if len(cl.Snapshot()) != 0 {
		t.Fatalf("member Snapshot = %+v, want empty", cl.Snapshot())
	}
	if p.count() != 1 {
		t.Fatalf("apply calls = %d, want 1", p.count())
	}
}

func TestLastLiveKeyFallsToMember(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1"}})
	cl := New(Config{Keys: kb, Threshold: 3}, p.apply, k.Now, nil)

	for i := range 3 {
		at := t0.Add(time.Duration(i+1) * time.Second)
		row := bifrost.Log{
			ID: "r" + string(rune('1'+i)), Timestamp: at, Provider: "or", Model: "a", Status: "error",
			ErrorDetails: failure(http.StatusTooManyRequests, 0),
			AttemptTrail: []bifrost.KeyAttempt{
				{KeyID: "k1", FailureClass: "rate_limit", StatusCode: statusPtr(http.StatusTooManyRequests)},
			},
		}
		cl.handle(t.Context(), row, func(context.Context, string) (bifrost.Log, error) { return row, nil }, t0)
	}

	if !cl.KeyLive("k1") || len(cl.KeySnapshot()) != 0 {
		t.Fatalf("last live key cooled: live=%v snap=%+v", cl.KeyLive("k1"), cl.KeySnapshot())
	}
	wantMember := []Cooling{{Target: a, Until: t0.Add(DefaultCooldown), Reason: "429"}}
	if got := cl.Snapshot(); !reflect.DeepEqual(got, wantMember) {
		t.Fatalf("member Snapshot = %+v, want %+v", got, wantMember)
	}
	if p.count() != 1 {
		t.Fatalf("apply calls = %d, want 1", p.count())
	}
}

func TestUnknownKeyIgnored(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	at := t0.Add(time.Second)
	row := bifrost.Log{
		ID: "r1", Timestamp: at, Provider: "or", Model: "a", Status: "error",
		ErrorDetails: failure(http.StatusPaymentRequired, 0),
		AttemptTrail: []bifrost.KeyAttempt{
			{KeyID: "remora-oauth-key", FailureClass: "quota", StatusCode: statusPtr(http.StatusPaymentRequired)},
		},
	}
	cl.handle(t.Context(), row, func(context.Context, string) (bifrost.Log, error) { return row, nil }, t0)

	if len(cl.KeySnapshot()) != 0 {
		t.Fatalf("KeySnapshot = %+v, want empty", cl.KeySnapshot())
	}
	if n, last := cl.KeyFailures("remora-oauth-key", at); n != 0 || !last.IsZero() {
		t.Fatalf("KeyFailures(unknown) = (%d, %v), want (0, zero)", n, last)
	}
	wantMember := []Cooling{{Target: a, Until: t0.Add(DefaultCooldown), Reason: "402"}}
	if got := cl.Snapshot(); !reflect.DeepEqual(got, wantMember) {
		t.Fatalf("member Snapshot = %+v, want %+v", got, wantMember)
	}
}

func TestEndKeyCooling(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	row := bifrost.Log{
		ID: "r1", Timestamp: t0.Add(time.Second), Provider: "or", Model: "a", Status: "error",
		ErrorDetails: failure(http.StatusTooManyRequests, 60000),
		AttemptTrail: []bifrost.KeyAttempt{
			{KeyID: "k1", FailureClass: "rate_limit", StatusCode: statusPtr(http.StatusTooManyRequests), RetryAfterMS: 60000},
		},
	}
	cl.handle(t.Context(), row, func(context.Context, string) (bifrost.Log, error) { return row, nil }, t0)
	if cl.KeyLive("k1") || p.count() != 1 {
		t.Fatalf("precondition failed: live=%v apply=%d", cl.KeyLive("k1"), p.count())
	}

	if err := cl.EndKeyCooling(t.Context(), "k1"); err != nil {
		t.Fatal(err)
	}
	if !cl.KeyLive("k1") || len(cl.KeySnapshot()) != 0 {
		t.Fatalf("after EndKeyCooling: live=%v snap=%+v", cl.KeyLive("k1"), cl.KeySnapshot())
	}
	if p.count() != 2 {
		t.Fatalf("apply calls = %d, want 2", p.count())
	}

	// Ending cooldown for a key that is not cooling does not apply.
	if err := cl.EndKeyCooling(t.Context(), "k1"); err != nil {
		t.Fatal(err)
	}
	if p.count() != 2 {
		t.Fatalf("apply calls after no-op EndKeyCooling = %d, want 2", p.count())
	}
}

func TestKeyFailures24h(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	record := func(id string, at time.Time) {
		k.Set(at)
		row := bifrost.Log{
			ID: id, Timestamp: at, Provider: "or", Model: "a", Status: "error",
			ErrorDetails: failure(http.StatusTooManyRequests, 0),
			AttemptTrail: []bifrost.KeyAttempt{
				{KeyID: "k1", FailureClass: "rate_limit", StatusCode: statusPtr(http.StatusTooManyRequests)},
			},
		}
		cl.handle(t.Context(), row, func(context.Context, string) (bifrost.Log, error) { return row, nil }, t0)
	}

	record("r1", t0)
	t23 := t0.Add(23 * time.Hour)
	record("r2", t23)

	if n, last := cl.KeyFailures("k1", t23); n != 2 || !last.Equal(t23) {
		t.Fatalf("KeyFailures(t0+23h) = (%d, %v), want (2, %v)", n, last, t23)
	}
	t25 := t0.Add(25 * time.Hour)
	if n, last := cl.KeyFailures("k1", t25); n != 1 || !last.Equal(t23) {
		t.Fatalf("KeyFailures(t0+25h) = (%d, %v), want (1, %v)", n, last, t23)
	}
	t48 := t0.Add(48 * time.Hour)
	if n, last := cl.KeyFailures("k1", t48); n != 0 || !last.IsZero() {
		t.Fatalf("KeyFailures(t0+48h) = (%d, %v), want (0, zero)", n, last)
	}
}

func TestNilKeyBookKeepsMemberBehaviour(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	cl := New(Config{Threshold: 3}, p.apply, k.Now, nil)

	for i := range 3 {
		at := t0.Add(time.Duration(i+1) * time.Second)
		row := bifrost.Log{
			ID: "r" + string(rune('1'+i)), Timestamp: at, Provider: "or", Model: "a", Status: "error",
			ErrorDetails: failure(http.StatusTooManyRequests, 0),
			AttemptTrail: []bifrost.KeyAttempt{
				{KeyID: "k1", FailureClass: "rate_limit", StatusCode: statusPtr(http.StatusTooManyRequests), RetryAfterMS: 6000},
			},
		}
		cl.handle(t.Context(), row, func(context.Context, string) (bifrost.Log, error) { return row, nil }, t0)
	}

	if len(cl.KeySnapshot()) != 0 {
		t.Fatalf("KeySnapshot with nil Keys = %+v, want empty", cl.KeySnapshot())
	}
	wantMember := []Cooling{{Target: a, Until: t0.Add(DefaultCooldown), Reason: "429"}}
	if got := cl.Snapshot(); !reflect.DeepEqual(got, wantMember) {
		t.Fatalf("member Snapshot = %+v, want %+v", got, wantMember)
	}
}

func TestKeySnapshotSortedAndSecondKeyIsLastLive(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2", "k3"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	cool := func(id, keyID string, retryMS int64) {
		row := bifrost.Log{
			ID: id, Timestamp: t0.Add(time.Second), Provider: "or", Model: "a", Status: "error",
			ErrorDetails: failure(http.StatusTooManyRequests, retryMS),
			AttemptTrail: []bifrost.KeyAttempt{
				{KeyID: keyID, FailureClass: "rate_limit", StatusCode: statusPtr(http.StatusTooManyRequests), RetryAfterMS: retryMS},
			},
		}
		cl.handle(t.Context(), row, func(context.Context, string) (bifrost.Log, error) { return row, nil }, t0)
	}

	cool("r1", "k3", 10000)
	cool("r2", "k1", 5000)
	// KeySnapshot must be sorted by KeyID (k1 before k3).
	wantSnap := []KeyCooling{
		{KeyID: "k1", Until: t0.Add(5 * time.Second), Reason: "429"},
		{KeyID: "k3", Until: t0.Add(10 * time.Second), Reason: "429"},
	}
	if got := cl.KeySnapshot(); !reflect.DeepEqual(got, wantSnap) {
		t.Fatalf("KeySnapshot = %+v, want %+v", got, wantSnap)
	}

	// k2 is now the last live key, so a 429 on k2 must fall through to the member rather than cooling k2.
	for i := range DefaultThreshold {
		cool("r3-"+string(rune('0'+i)), "k2", 8000)
	}
	if !cl.KeyLive("k2") {
		t.Fatalf("last live key k2 cooled")
	}
	if got := cl.Snapshot(); len(got) != 1 || got[0].Target != a {
		t.Fatalf("member Snapshot = %+v, want %+v cooling", got, a)
	}
}

func TestSonioxEngineProviderNormalizesToPublicProvider(t *testing.T) {
	k := &clock{now: t0}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"soniox": {"ks1", "ks2"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	row := bifrost.Log{
		ID: "s1", Timestamp: t0.Add(time.Second), Provider: bifrost.SonioxProvider, Model: "stt-async-v5",
		Status: "success", NumberOfRetries: 1,
		AttemptTrail: []bifrost.KeyAttempt{
			{KeyID: "ks1", FailureClass: "credential", StatusCode: statusPtr(http.StatusUnauthorized)},
			{KeyID: "ks2"},
		},
	}
	cl.handle(t.Context(), row, func(context.Context, string) (bifrost.Log, error) { return row, nil }, t0)

	if want := []disabledCall{{id: "ks1", reason: disabledReason401}}; !reflect.DeepEqual(kb.disabled, want) {
		t.Fatalf("soniox disabled = %+v, want %+v", kb.disabled, want)
	}
	if n, _ := cl.KeyFailures("ks1", t0.Add(2*time.Second)); n != 1 {
		t.Fatalf("soniox ks1 failures = %d, want 1", n)
	}
}

func TestStale401AfterKeyResetIgnored(t *testing.T) {
	k := &clock{now: t0.Add(10 * time.Second)}
	p := &applier{}
	kb := newFakeKeyBook(map[string][]string{"or": {"k1", "k2"}})
	cl := New(Config{Keys: kb}, p.apply, k.Now, nil)

	// Simulate operator replacing k1's secret or re-enabling k1 at t0+10s.
	if err := cl.EndKeyCooling(t.Context(), "k1"); err != nil {
		t.Fatalf("EndKeyCooling: %v", err)
	}

	// Late-arriving log row from a request that started at t0+5s (before the reset) must NOT disable k1.
	stale := bifrost.Log{
		ID: "stale", Timestamp: t0.Add(5 * time.Second), Provider: "or", Model: "a",
		Status: "success", NumberOfRetries: 1,
		AttemptTrail: []bifrost.KeyAttempt{
			{KeyID: "k1", FailureClass: "credential", StatusCode: statusPtr(http.StatusUnauthorized)},
			{KeyID: "k2"},
		},
	}
	cl.handle(t.Context(), stale, func(context.Context, string) (bifrost.Log, error) { return stale, nil }, t0)
	if len(kb.disabled) != 0 {
		t.Fatalf("stale 401 disabled replaced key: %+v", kb.disabled)
	}

	// A genuinely newer 401 after t0+10s still disables k1.
	fresh := bifrost.Log{
		ID: "fresh", Timestamp: t0.Add(15 * time.Second), Provider: "or", Model: "a",
		Status: "success", NumberOfRetries: 1,
		AttemptTrail: []bifrost.KeyAttempt{
			{KeyID: "k1", FailureClass: "credential", StatusCode: statusPtr(http.StatusUnauthorized)},
			{KeyID: "k2"},
		},
	}
	cl.handle(t.Context(), fresh, func(context.Context, string) (bifrost.Log, error) { return fresh, nil }, t0)
	if want := []disabledCall{{id: "k1", reason: disabledReason401}}; !reflect.DeepEqual(kb.disabled, want) {
		t.Fatalf("fresh 401 disabled = %+v, want %+v", kb.disabled, want)
	}
}
