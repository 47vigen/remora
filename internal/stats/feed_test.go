package stats

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/47vigen/remora/internal/cost"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/prices"
	"github.com/47vigen/remora/internal/store"
)

// feedLogs mimics the list's inclusive bounds and offset, over a fixed timestamp-ordered fixture.
type feedLogs struct {
	mu    sync.Mutex
	rows  []bifrost.Log
	reads []feedRead
}

type feedRead struct {
	at time.Time
	bifrost.LogFilter
}

func (f *feedLogs) SearchLogs(_ context.Context, q bifrost.LogFilter) (bifrost.LogPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, feedRead{time.Now(), q})
	var matched []bifrost.Log
	for _, row := range f.rows {
		if (q.Start == nil || !row.Timestamp.Before(*q.Start)) && (q.End == nil || !row.Timestamp.After(*q.End)) {
			matched = append(matched, row)
		}
	}
	lo := min(q.Offset, len(matched))
	return bifrost.LogPage{Logs: matched[lo:min(lo+q.Limit, len(matched))], Total: int64(len(matched))}, nil
}

func (*feedLogs) GetLog(context.Context, string) (bifrost.Log, error) {
	return bifrost.Log{}, bifrost.ErrNotFound
}

func feedRow(id string, at time.Time) bifrost.Log {
	return bifrost.Log{ID: id, Timestamp: at, Status: "success", Provider: "p", Model: "m"}
}

type noopSink struct{}

func (noopSink) Price(row bifrost.Log) store.RequestCost {
	return store.RequestCost{
		LogID:           row.ID,
		At:              row.Timestamp.UTC(),
		Provider:        row.Provider,
		Model:           row.Model,
		KeyID:           row.SelectedKeyID,
		ActualState:     "unpriced",
		EquivalentState: "unpriced",
	}
}

func (noopSink) RequestCosts(context.Context, []string) (map[string]store.RequestCost, error) {
	return nil, nil
}
func (noopSink) RecordCosts(context.Context, []store.RequestCost) error { return nil }
func (noopSink) PruneRequestCost(context.Context, time.Time) error      { return nil }

func testRows(logs []bifrost.Log) []Row {
	out := make([]Row, len(logs))
	for i, r := range logs {
		out[i] = Row{Log: r}
	}
	return out
}

func TestFeedResumesFromCursor(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	at := time.Now().UTC().Truncate(time.Minute).Add(-time.Hour)
	end := at.Add(time.Minute)
	// The engine's timestamp sort need not break ties by ID. More than one page can share a timestamp.
	var rows []bifrost.Log
	for i := 205; i >= 0; i-- {
		rows = append(rows, feedRow(fmt.Sprintf("%03d", i), at))
	}
	ctx := t.Context()
	must(t, s.IngestPage(ctx, testRows(rows[4:]), feedCursor, Cursor{at, "201"}))
	must(t, s.Prune(ctx, time.Now().Add(time.Hour), 7)) // resume must not rely on replay IDs
	src := &feedLogs{rows: rows}
	backfill(ctx, s, src, end, time.Nanosecond, noopSink{}, slog.New(slog.DiscardHandler))
	got, err := s.Query(ctx, at, end, 0, nil)
	must(t, err)
	if got.Summary.Requests != 206 {
		t.Fatalf("requests = %d, want 206 after resuming tied timestamps", got.Summary.Requests)
	}
	if len(src.reads) != 2 || !src.reads[0].Start.Equal(at) || src.reads[1].Offset != 200 {
		t.Fatalf("want two pages from the cursor's inclusive timestamp, got %+v", src.reads)
	}
}

func TestFeedBackfillPaced(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	synctest.Test(t, func(t *testing.T) {
		end := time.Now().Add(-10 * time.Minute)
		src := &feedLogs{}
		for i := range 405 {
			src.rows = append(src.rows, feedRow(fmt.Sprint(i), end.Add(time.Duration(i-405)*time.Second)))
		}
		backfill(t.Context(), s, src, end, 500*time.Millisecond, noopSink{}, slog.New(slog.DiscardHandler))
		if len(src.reads) != 3 {
			t.Fatalf("list reads = %d, want 3", len(src.reads))
		}
		for i, read := range src.reads {
			if read.Limit != 200 || !read.NoContent || read.Order != "asc" || read.SortBy != "timestamp" || !read.End.Equal(end) {
				t.Fatalf("backfill read %d: %+v", i, read.LogFilter)
			}
			if i != 0 && read.at.Sub(src.reads[i-1].at) < 500*time.Millisecond {
				t.Fatalf("backfill page %d was not paced: %v", i, read.at.Sub(src.reads[i-1].at))
			}
		}
		if want := end.Add(10*time.Minute - 8*24*time.Hour); !src.reads[0].Start.Equal(want) {
			t.Fatalf("empty store starts at %v, want %v", src.reads[0].Start, want)
		}
	})
}

func TestFeedCheckpointsLiveAfterBackfill(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	synctest.Test(t, func(t *testing.T) {
		at := time.Now().Add(-time.Second)
		src := &feedLogs{rows: []bifrost.Log{feedRow("live", at)}}
		log := slog.New(slog.DiscardHandler)
		run := func(forTime time.Duration) {
			tail := bifrost.NewTail(src, time.Minute, nil, log)
			ctx, cancel := context.WithCancel(t.Context())
			wait := StartFeed(ctx, s, src, tail, time.Second, 7, noopSink{}, log)
			go tail.Run(ctx)
			time.Sleep(forTime)
			cancel()
			wait()
		}
		run(20 * time.Minute)
		// Simulate a restart after the replay IDs have expired. Backfill must not reread a settled live row.
		must(t, s.Prune(t.Context(), time.Now(), 7))
		run(2 * time.Minute)
		got, err := s.Query(t.Context(), at, at, 0, nil)
		must(t, err)
		if got.Summary.Requests != 1 {
			t.Fatalf("settled live row counted %d times, want 1", got.Summary.Requests)
		}
	})
}

func TestFeedDoesNotDoubleCount(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		boundary := now.Add(time.Second - 10*time.Minute)
		src := &feedLogs{rows: []bifrost.Log{
			feedRow("historical", boundary.Add(-time.Second)),
			feedRow("overlap", boundary),
			feedRow("latest", now),
		}}
		log := slog.New(slog.DiscardHandler)
		tail := bifrost.NewTail(src, time.Second, nil, log)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wait := StartFeed(ctx, s, src, tail, time.Second, 7, noopSink{}, log)
		defer func() { cancel(); wait() }()
		go tail.Run(ctx)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		got, err := s.Query(ctx, boundary.Add(-time.Second), now, 0, nil)
		must(t, err)
		if got.Summary.Requests != 3 {
			t.Fatalf("requests = %d, want one historical + one overlapping + one live", got.Summary.Requests)
		}
		backfillReads := 0
		for _, read := range src.reads {
			if read.End != nil {
				backfillReads++
				if !read.End.Equal(boundary) {
					t.Fatalf("backfill end = %v, want first tail window at %v", read.End, boundary)
				}
			}
		}
		if backfillReads != 1 {
			t.Fatalf("backfill reads = %d, want 1", backfillReads)
		}
	})
}

type recordingSink struct {
	mu           sync.Mutex
	priced       []string
	recorded     []store.RequestCost
	prunedBefore []time.Time
	onRecord     func(ctx context.Context, rows []store.RequestCost) error
}

func (r *recordingSink) Price(row bifrost.Log) store.RequestCost {
	r.mu.Lock()
	r.priced = append(r.priced, row.ID)
	r.mu.Unlock()
	return store.RequestCost{
		LogID:           row.ID,
		At:              row.Timestamp.UTC(),
		Provider:        row.Provider,
		Model:           row.Model,
		KeyID:           row.SelectedKeyID,
		ActualUSD:       new(0.25),
		EquivalentUSD:   new(1.0),
		ActualState:     "exact",
		EquivalentState: "exact",
	}
}

func (r *recordingSink) RequestCosts(_ context.Context, _ []string) (map[string]store.RequestCost, error) {
	return nil, nil
}

func (r *recordingSink) RecordCosts(ctx context.Context, rows []store.RequestCost) error {
	r.mu.Lock()
	r.recorded = append(r.recorded, rows...)
	fn := r.onRecord
	r.mu.Unlock()
	if fn != nil {
		return fn(ctx, rows)
	}
	return nil
}

func (r *recordingSink) PruneRequestCost(_ context.Context, before time.Time) error {
	r.mu.Lock()
	r.prunedBefore = append(r.prunedBefore, before)
	r.mu.Unlock()
	return nil
}

func TestFeedRecordsCosts(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	synctest.Test(t, func(t *testing.T) {
		at := time.Now().UTC().Truncate(time.Minute)
		var rollupRequestsDuringRecord int64 = -1
		sink := &recordingSink{
			onRecord: func(ctx context.Context, _ []store.RequestCost) error {
				// RecordCosts must run before the rollup write.
				res, err := s.Query(ctx, at.Add(-time.Minute), at.Add(time.Minute), 0, nil)
				if err != nil {
					return err
				}
				rollupRequestsDuringRecord = res.Summary.Requests
				return nil
			},
		}
		src := &feedLogs{rows: []bifrost.Log{
			{ID: "proc-1", Timestamp: at, Status: "processing", Provider: "up-a", Model: "gpt-x1"},
			{ID: "term-1", Timestamp: at, Status: "success", Provider: "up-a", Model: "gpt-x1"},
			{ID: "term-2", Timestamp: at, Status: "error", Provider: "up-a", Model: "gpt-x1"},
		}}
		backfill(t.Context(), s, src, at.Add(time.Second), time.Nanosecond, sink, slog.New(slog.DiscardHandler))

		if rollupRequestsDuringRecord != 0 {
			t.Fatalf("rollup requests during RecordCosts = %d, want 0 (sink must run before rollup)", rollupRequestsDuringRecord)
		}
		if len(sink.priced) != 2 || sink.priced[0] != "term-1" || sink.priced[1] != "term-2" {
			t.Fatalf("priced = %v, want [term-1 term-2] (never processing)", sink.priced)
		}
		if len(sink.recorded) != 2 || sink.recorded[0].LogID != "term-1" || sink.recorded[1].LogID != "term-2" {
			t.Fatalf("recorded = %+v, want term-1 and term-2 once each", sink.recorded)
		}
		res, err := s.Query(t.Context(), at, at, 0, nil)
		must(t, err)
		if res.Summary.Requests != 2 || math.Abs(res.Summary.ActualUSD-0.5) > 1e-12 ||
			math.Abs(res.Summary.EquivalentUSD-2.0) > 1e-12 || math.Abs(res.Summary.SavingUSD-1.5) > 1e-12 {
			t.Fatalf("rollup summary = %+v", res.Summary)
		}

		// Processing-only batch reaches rollup unpriced and never calls the sink.
		sink.priced = nil
		sink.recorded = nil
		must(t, commit(t.Context(), s, sink, []bifrost.Log{
			{ID: "proc-2", Timestamp: at, Status: "processing", Provider: "up-a", Model: "gpt-x1"},
		}, "", Cursor{}))
		if len(sink.priced) != 0 || len(sink.recorded) != 0 {
			t.Fatalf("processing row reached sink: priced=%v recorded=%v", sink.priced, sink.recorded)
		}

		// Hourly prune prunes request_cost at now - (rawDays+2) days.
		tail := bifrost.NewTail(&feedLogs{}, time.Minute, nil, slog.New(slog.DiscardHandler))
		ctx, cancel := context.WithCancel(t.Context())
		wait := StartFeed(ctx, s, &feedLogs{}, tail, time.Second, 7, sink, slog.New(slog.DiscardHandler))
		go tail.Run(ctx)
		time.Sleep(time.Hour + time.Second)
		cancel()
		wait()

		sink.mu.Lock()
		prunes := append([]time.Time(nil), sink.prunedBefore...)
		sink.mu.Unlock()
		if len(prunes) == 0 {
			t.Fatal("expected hourly prune to call PruneRequestCost")
		}
		expectedCutoff := time.Now().UTC().AddDate(0, 0, -9)
		if diff := expectedCutoff.Sub(prunes[len(prunes)-1]); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("PruneRequestCost before = %v, want ~%v (rawDays+2 = 9d)", prunes[len(prunes)-1], expectedCutoff)
		}
	})
}

type realCostSink struct {
	pricer *cost.Pricer
	store  *store.Store
}

func (r realCostSink) Price(row bifrost.Log) store.RequestCost { return r.pricer.Price(row) }

func (r realCostSink) RequestCosts(ctx context.Context, ids []string) (map[string]store.RequestCost, error) {
	return r.store.RequestCosts(ctx, ids)
}

func (r realCostSink) RecordCosts(ctx context.Context, rows []store.RequestCost) error {
	return r.store.RecordCosts(ctx, rows)
}

func (r realCostSink) PruneRequestCost(ctx context.Context, before time.Time) error {
	return r.store.PruneRequestCost(ctx, before)
}

func openMainStoreForFeed(t *testing.T) (*store.Store, *cost.Pricer) {
	t.Helper()
	mainStore, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "remora.db"))
	must(t, err)
	t.Cleanup(func() { must(t, mainStore.Close()) })
	cat := prices.NewCatalog([]store.CatalogEntry{
		{Source: "openai", Model: "gpt-x1", Input: 2, Output: 8},
	})
	pricer := cost.New(cost.Deps{
		Catalog: func() *prices.Catalog { return cat },
	})
	return mainStore, pricer
}

func TestFeedReplayDoesNotDoubleDaily(t *testing.T) {
	ctx := t.Context()
	mainStore, pricer := openMainStoreForFeed(t)
	sink := realCostSink{pricer: pricer, store: mainStore}

	// A first backfill reads only the last eight days.
	at := time.Now().UTC().Truncate(time.Minute).Add(-time.Hour)
	usage := &bifrost.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}
	src := &feedLogs{rows: []bifrost.Log{
		{ID: "r1", Timestamp: at, Status: "success", Provider: "up-a", Model: "gpt-x1", SelectedKeyID: "k1", TokenUsage: usage},
		{ID: "r2", Timestamp: at.Add(time.Second), Status: "success", Provider: "up-a", Model: "gpt-x1", SelectedKeyID: "k1", TokenUsage: usage},
		{ID: "r3", Timestamp: at.Add(2 * time.Second), Status: "success", Provider: "up-a", Model: "gpt-x1", SelectedKeyID: "k1", TokenUsage: usage},
	}}

	statsPath := filepath.Join(t.TempDir(), "stats.db")
	s, err := Open(ctx, statsPath)
	must(t, err)
	backfill(ctx, s, src, at.Add(time.Minute), time.Nanosecond, sink, slog.New(slog.DiscardHandler))
	must(t, s.Close())

	beforeDaily, err := mainStore.DailyCosts(ctx, "", "")
	must(t, err)
	if len(beforeDaily) != 1 || beforeDaily[0].Requests != 3 {
		t.Fatalf("daily before replay = %+v, want 1 bucket with 3 requests", beforeDaily)
	}

	// Drop stats.db (simulating a schema rebuild) and re-run backfill.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(statsPath + suffix)
	}
	s = openTestStore(t, statsPath)
	backfill(ctx, s, src, at.Add(time.Minute), time.Nanosecond, sink, slog.New(slog.DiscardHandler))

	afterDaily, err := mainStore.DailyCosts(ctx, "", "")
	must(t, err)
	if len(afterDaily) != 1 || afterDaily[0] != beforeDaily[0] {
		t.Fatalf("daily after replay = %+v, want unchanged %+v", afterDaily, beforeDaily)
	}
	res, err := s.Query(ctx, at, at.Add(time.Minute), 0, nil)
	must(t, err)
	if res.Summary.Requests != 3 {
		t.Fatalf("rebuilt rollup requests = %d, want 3", res.Summary.Requests)
	}
}

type retryTestSink struct {
	realCostSink
	recordCalls atomic.Int32
	lookupCalls atomic.Int32
	onLookup    func(n int32)
}

func (r *retryTestSink) RequestCosts(ctx context.Context, ids []string) (map[string]store.RequestCost, error) {
	n := r.lookupCalls.Add(1)
	if r.onLookup != nil {
		r.onLookup(n)
	}
	return r.realCostSink.RequestCosts(ctx, ids)
}

func (r *retryTestSink) RecordCosts(ctx context.Context, rows []store.RequestCost) error {
	r.recordCalls.Add(1)
	return r.realCostSink.RecordCosts(ctx, rows)
}

func TestFeedRetriesAfterRollupFailure(t *testing.T) {
	mainStore, pricer := openMainStoreForFeed(t)
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		_, err := s.db.ExecContext(ctx, `CREATE TRIGGER fail_once BEFORE INSERT ON minute BEGIN SELECT RAISE(ABORT, 'boom'); END`)
		must(t, err)

		sink := &retryTestSink{
			realCostSink: realCostSink{pricer: pricer, store: mainStore},
			onLookup: func(n int32) {
				if n == 2 {
					_, _ = s.db.ExecContext(ctx, `DROP TRIGGER fail_once`)
				}
			},
		}

		at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
		usage := &bifrost.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}
		src := &feedLogs{rows: []bifrost.Log{
			{ID: "x1", Timestamp: at, Status: "success", Provider: "up-a", Model: "gpt-x1", SelectedKeyID: "k1", TokenUsage: usage},
			{ID: "x2", Timestamp: at.Add(time.Second), Status: "success", Provider: "up-a", Model: "gpt-x1", SelectedKeyID: "k1", TokenUsage: usage},
		}}

		backfill(ctx, s, src, at.Add(time.Minute), time.Nanosecond, sink, slog.New(slog.DiscardHandler))

		if got := sink.lookupCalls.Load(); got != 2 {
			t.Fatalf("RequestCosts calls = %d, want 2", got)
		}
		if got := sink.recordCalls.Load(); got != 1 {
			t.Fatalf("RecordCosts calls = %d, want 1 (retry reuses persisted request_cost)", got)
		}
		daily, err := mainStore.DailyCosts(ctx, "", "")
		must(t, err)
		if len(daily) != 1 || daily[0].Requests != 2 {
			t.Fatalf("cost_daily after retry = %+v, want 2 requests counted once", daily)
		}
		res, err := s.Query(ctx, at, at.Add(time.Minute), 0, nil)
		must(t, err)
		if res.Summary.Requests != 2 {
			t.Fatalf("rollup requests after retry = %d, want 2", res.Summary.Requests)
		}
	})
}

func TestFeedRebuildReusesPersistedCosts(t *testing.T) {
	ctx := t.Context()
	mainStore, err := store.Open(ctx, filepath.Join(t.TempDir(), "remora.db"))
	must(t, err)
	t.Cleanup(func() { must(t, mainStore.Close()) })

	cat := prices.NewCatalog([]store.CatalogEntry{
		{Source: "openai", Model: "gpt-x1", Input: 2, Output: 8},
	})
	pricer := cost.New(cost.Deps{
		Billings:  mainStore.Billings,
		Overrides: mainStore.PriceOverrides,
		Catalog:   func() *prices.Catalog { return cat },
	})
	must(t, pricer.Refresh(ctx))
	sink := realCostSink{pricer: pricer, store: mainStore}

	// A first backfill reads only the last eight days.
	at := time.Now().UTC().Truncate(time.Minute).Add(-time.Hour)
	usage := &bifrost.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}
	src := &feedLogs{rows: []bifrost.Log{
		{ID: "m1", Timestamp: at, Status: "success", Provider: "up-a", Model: "gpt-x1", SelectedKeyID: "k1", TokenUsage: usage},
	}}

	statsPath := filepath.Join(t.TempDir(), "stats.db")
	s, err := Open(ctx, statsPath)
	must(t, err)
	backfill(ctx, s, src, at.Add(time.Minute), time.Nanosecond, sink, slog.New(slog.DiscardHandler))
	firstRes, err := s.Query(ctx, at, at.Add(time.Minute), 0, nil)
	must(t, err)
	must(t, s.Close())
	if firstRes.Summary.ActualUSD <= 0 {
		t.Fatalf("initial metered actual = %v, want > 0", firstRes.Summary.ActualUSD)
	}

	// Switch provider up-a to free, then rebuild stats.db.
	must(t, mainStore.Write(ctx, func(tx *store.Tx) error {
		return tx.SetBillings(ctx, []store.Billing{{Provider: "up-a", Mode: "free"}})
	}))
	must(t, pricer.Refresh(ctx))

	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(statsPath + suffix)
	}
	s = openTestStore(t, statsPath)
	backfill(ctx, s, src, at.Add(time.Minute), time.Nanosecond, sink, slog.New(slog.DiscardHandler))

	rebuilt, err := s.Query(ctx, at, at.Add(time.Minute), 0, nil)
	must(t, err)
	if math.Abs(rebuilt.Summary.ActualUSD-firstRes.Summary.ActualUSD) > 1e-12 {
		t.Fatalf("rebuilt actual = %v, want persisted %v", rebuilt.Summary.ActualUSD, firstRes.Summary.ActualUSD)
	}
	if math.Abs(rebuilt.Summary.SavingUSD-firstRes.Summary.SavingUSD) > 1e-12 {
		t.Fatalf("rebuilt saving = %v, want persisted %v", rebuilt.Summary.SavingUSD, firstRes.Summary.SavingUSD)
	}
}

func TestStoreCoverageLifecycleAndPrune(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		statsPath := filepath.Join(t.TempDir(), "stats.db")
		s := openTestStore(t, statsPath)

		// Before startup backfill finishes, coverage must report ok=false.
		if _, _, _, ok := s.Coverage(); ok {
			t.Fatal("Coverage() before StartFeed = ok, want false")
		}

		now := time.Now().UTC().Truncate(time.Second)
		src := &feedLogs{rows: []bifrost.Log{
			{ID: "done-1", Timestamp: now.Add(-2 * time.Minute), Status: "success", Provider: bifrost.OAuthProvider, Model: "codex/gpt-5"},
			{ID: "run-1", Timestamp: now.Add(-time.Second), Status: "processing", Provider: bifrost.OAuthProvider, Model: "codex/o3"},
		}}
		tail := bifrost.NewTail(src, time.Second, nil, slog.New(slog.DiscardHandler))
		stopFeed := StartFeed(ctx, s, src, tail, time.Nanosecond, 7, nil, slog.New(slog.DiscardHandler))
		tailDone := make(chan struct{})
		go func() {
			defer close(tailDone)
			tail.Run(ctx)
		}()

		time.Sleep(2 * time.Second)
		synctest.Wait()

		from, through, active, ok := s.Coverage()
		if !ok {
			t.Fatal("Coverage() after backfill = not ok, want true")
		}
		if from.After(now.AddDate(0, 0, -7)) {
			t.Fatalf("coveredFrom = %v, want <= 7 days before %v", from, now)
		}
		if through.Before(now) {
			t.Fatalf("coveredTo = %v, want >= %v", through, now)
		}
		if len(active) != 1 || active[0] != "codex/o3" {
			t.Fatalf("active models = %v, want [codex/o3]", active)
		}

		// Pruning must advance coveredFrom so pruned ranges are never claimed covered.
		future := now.AddDate(0, 0, 20)
		must(t, s.Prune(ctx, future, 7))
		prunedFrom, _, _, ok := s.Coverage()
		if !ok {
			t.Fatal("Coverage() after Prune = not ok, want true")
		}
		wantCutoff := future.UTC().AddDate(0, 0, -8)
		if prunedFrom.Before(wantCutoff) {
			t.Fatalf("coveredFrom after Prune = %v, want >= %v", prunedFrom, wantCutoff)
		}

		cancel()
		stopFeed()
		<-tailDone
	})
}

func TestBackfillDerivesStartCursorOnUpgradedDB(t *testing.T) {
	ctx := t.Context()
	statsPath := filepath.Join(t.TempDir(), "stats.db")
	s := openTestStore(t, statsPath)

	// Simulate an upgraded stats.db that has minute buckets and feedCursor, but no feedStartCursor yet.
	old := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	must(t, s.IngestPage(ctx, []Row{{
		Log: bifrost.Log{ID: "h1", Timestamp: old, Status: "success", Provider: bifrost.OAuthProvider, Model: "codex/gpt-5"},
	}}, feedCursor, Cursor{Timestamp: recent, ID: "h1"}))

	src := &feedLogs{}
	from, _, ok := backfill(ctx, s, src, recent.Add(time.Minute), time.Nanosecond, nil, slog.New(slog.DiscardHandler))
	if !ok {
		t.Fatal("backfill returned ok=false")
	}
	if !from.Equal(old) {
		t.Fatalf("derived coveredFrom = %v, want earliest minute bucket %v", from, old)
	}
	persisted, err := s.Cursor(ctx, feedStartCursor)
	must(t, err)
	if !persisted.Timestamp.Equal(old) {
		t.Fatalf("persisted feedStartCursor = %v, want %v", persisted.Timestamp, old)
	}
}
