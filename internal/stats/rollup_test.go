package stats

import (
	"database/sql"
	"math"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/store"
)

var epoch = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

func openTestStore(t testing.TB, path string) *Store {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { must(t, s.Close()) })
	return s
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRollupMatchesRaw(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	from, to := epoch, epoch.Add(59*time.Minute+59*time.Second)
	rng := rand.New(rand.NewPCG(3, 5)) // #nosec G404 -- deterministic test data.
	rows := make([]Row, 1000)
	for i := range rows {
		actual := float64(rng.IntN(15)) / 1024
		equiv := actual + float64(rng.IntN(5))/1024
		rows[i] = Row{
			Log: bifrost.Log{
				ID: strconv.Itoa(i), Timestamp: epoch.Add(time.Duration(rng.IntN(5400)-900) * time.Second),
				Provider: []string{"a", "b"}[rng.IntN(2)], Model: []string{"only-a", "shared", ""}[rng.IntN(3)],
				VirtualKeyID: new([]string{"v1", "v2"}[rng.IntN(2)]), RoutingRuleID: new("r"), SelectedKeyID: "k",
				FallbackIndex: rng.IntN(3), ParentRequestID: new("root"),
				Status:     []string{"success", "success", "error", "cancelled", "processing", "unknown"}[rng.IntN(6)],
				TokenUsage: &bifrost.TokenUsage{PromptTokens: int64(rng.IntN(50)), CompletionTokens: 5, TotalTokens: 7},
			},
			Cost: store.RequestCost{
				ActualUSD:     new(actual),
				EquivalentUSD: new(equiv),
			},
		}
		if rng.IntN(8) != 0 {
			rows[i].Latency = new(10 * math.Pow(1.2, rng.Float64()*52))
		}
	}
	for batch := range slices.Chunk(rows, 200) {
		must(t, s.Ingest(t.Context(), batch))
	}

	filter := func(d Dimensions) bool { return d.VirtualKeyID == "v1" && d.RoutingRuleID == "r" }
	result, err := s.Query(t.Context(), from, to, 600, filter,
		func(d Dimensions) bool { return d.Provider == "a" },
		func(d Dimensions) bool { return d.Model == "shared" && d.SelectedKeyID == "k" && d.FallbackIndex != 0 })
	must(t, err)
	base := func(r Row) bool { return *r.VirtualKeyID == "v1" }
	compareRaw(t, result.Summary, rows, from, to, base)
	compareRaw(t, result.Groups[0], rows, from, to, func(r Row) bool { return base(r) && r.Provider == "a" })
	compareRaw(t, result.Groups[1], rows, from, to, func(r Row) bool {
		return base(r) && r.Model == "shared" && r.SelectedKeyID == "k" && r.FallbackIndex != 0
	})
	if len(result.Series) != 6 {
		t.Fatalf("series buckets = %d, want 6", len(result.Series))
	}
	for i, point := range result.Series {
		start := from.Add(time.Duration(i) * 10 * time.Minute)
		if !point.Time.Equal(start) {
			t.Errorf("bucket time = %v, want %v", point.Time, start)
		}
		compareRaw(t, point.Summary, rows, start, minTime(start.Add(10*time.Minute-time.Nanosecond), to), base)
	}
	pairs, err := s.ModelPairs(t.Context(), from, to, filter)
	must(t, err)
	for _, p := range []ModelPair{{"a", "only-a"}, {"b", "only-a"}, {"a", "shared"}, {"b", "shared"}} {
		if !slices.Contains(pairs, p) {
			t.Errorf("missing pair %v in %v", p, pairs)
		}
	}
	if len(pairs) != 4 {
		t.Errorf("unexpected pairs: %v", pairs)
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func compareRaw(t *testing.T, got Summary, rows []Row, from, to time.Time, filter func(Row) bool) {
	t.Helper()
	var want Summary
	var success int
	var latency []float64
	for _, r := range rows {
		if r.Timestamp.Before(from) || r.Timestamp.After(to) || !filter(r) {
			continue
		}
		switch r.Status {
		case "success":
			success++
			if r.Latency != nil {
				latency = append(latency, *r.Latency)
			}
		case "error":
			want.Errors++
		case "cancelled":
		default:
			continue
		}
		want.Requests++
		want.PromptTokens += r.TokenUsage.PromptTokens
		want.CompletionTokens += r.TokenUsage.CompletionTokens
		want.TotalTokens += r.TokenUsage.TotalTokens
		cr, cw := r.TokenUsage.Cache()
		want.CacheReadTokens += cr
		want.CacheWriteTokens += cw
		if r.Cost.ActualUSD != nil {
			want.ActualUSD += *r.Cost.ActualUSD
		} else {
			want.UnpricedActual++
		}
		if r.Cost.EquivalentUSD != nil {
			want.EquivalentUSD += *r.Cost.EquivalentUSD
		} else {
			want.UnpricedEquivalent++
		}
		want.SavingUSD += r.Cost.Saving()
	}
	slices.Sort(latency)
	for _, q := range []struct {
		p   float64
		got *float64
	}{{.5, got.LatencyP50Ms}, {.95, got.LatencyP95Ms}} {
		rank := int(math.Ceil(q.p * float64(success)))
		if rank > success-rank+1 {
			rank = len(latency) - (success - rank)
		}
		if rank <= 0 || rank > len(latency) {
			if q.got != nil {
				t.Errorf("p%v = %v, want nil", q.p*100, *q.got)
			}
		} else if exact := latency[rank-1]; q.got == nil || math.Abs(*q.got/exact-1) > .1 {
			t.Errorf("p%v = %v, want within 10%% of %v", q.p*100, q.got, exact)
		}
	}
	got.LatencyP50Ms, got.LatencyP95Ms = nil, nil
	if math.Abs(got.ActualUSD-want.ActualUSD) > 1e-9 ||
		math.Abs(got.EquivalentUSD-want.EquivalentUSD) > 1e-9 ||
		math.Abs(got.SavingUSD-want.SavingUSD) > 1e-9 {
		t.Fatalf("rollup costs = %+v, raw = %+v", got, want)
	}
	got.ActualUSD, got.EquivalentUSD, got.SavingUSD = 0, 0, 0
	want.ActualUSD, want.EquivalentUSD, want.SavingUSD = 0, 0, 0
	if got != want {
		t.Fatalf("rollup = %+v, raw = %+v", got, want)
	}
}

func TestRollupLatencyEncoding(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	rows := make([]Row, 201)
	for i := range rows {
		rows[i] = Row{Log: bifrost.Log{
			ID: strconv.Itoa(i), Timestamp: epoch.Add(time.Duration(i/200) * time.Minute),
			Status: "success", Latency: new(10.0),
		}}
	}
	rows[200].Latency = new(99.0)
	must(t, s.Ingest(t.Context(), rows))
	res, err := s.Query(t.Context(), epoch, epoch.Add(time.Minute), 120, nil)
	must(t, err)
	if res.Summary.LatencyP95Ms == nil || *res.Summary.LatencyP95Ms > 11 || *res.Summary.LatencyP95Ms < 10 {
		t.Fatalf("lost the multi-byte count in bin zero: %+v", res.Summary)
	}
}

func TestRollupExactlyOnce(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "stats.db")
	s := openTestStore(t, path)
	now := time.Now().UTC()
	stamp := now.AddDate(0, 0, -7).Truncate(time.Minute)
	rows := []Row{
		{Log: bifrost.Log{ID: "root", Timestamp: stamp, Status: "processing"}},
		{Log: bifrost.Log{ID: "fallback", ParentRequestID: new("root"), FallbackIndex: 1, Timestamp: stamp, Status: "success"}},
	}
	must(t, s.Ingest(ctx, rows))
	rows[0].Status = "error"
	pos := Cursor{Timestamp: stamp.Add(time.Nanosecond), ID: "fallback"}
	must(t, s.IngestPage(ctx, rows, "backfill", pos))
	must(t, s.Close())
	s = openTestStore(t, path)
	got, err := s.Cursor(ctx, "backfill")
	must(t, err)
	if got != pos {
		t.Errorf("cursor = %+v, want %+v", got, pos)
	}
	// A historical page just seen by backfill is still protected when pruning runs.
	must(t, s.Prune(ctx, now, 7))
	must(t, s.Ingest(ctx, rows))
	res, err := s.Query(ctx, stamp, stamp, 60, nil)
	must(t, err)
	if res.Summary != (Summary{Requests: 2, Errors: 1, UnpricedActual: 2, UnpricedEquivalent: 2}) {
		t.Fatalf("summary after reopen/replay = %+v", res.Summary)
	}

	_, err = s.db.ExecContext(ctx, `CREATE TRIGGER reject BEFORE UPDATE ON minute BEGIN SELECT RAISE(ABORT, 'reject'); END`)
	must(t, err)
	rows = []Row{{Log: bifrost.Log{ID: "new", Timestamp: stamp, Status: "error"}}}
	if err := s.IngestPage(ctx, rows, "backfill", Cursor{Timestamp: stamp, ID: "new"}); err == nil {
		t.Fatal("expected ingest to fail")
	}
	got, err = s.Cursor(ctx, "backfill")
	must(t, err)
	if got != pos {
		t.Errorf("cursor advanced on failed ingest: %+v", got)
	}
	_, err = s.db.ExecContext(ctx, "DROP TRIGGER reject")
	must(t, err)
	must(t, s.Ingest(ctx, rows))
	res, err = s.Query(ctx, stamp, stamp, 0, nil)
	must(t, err)
	if res.Summary != (Summary{Requests: 3, Errors: 2, UnpricedActual: 3, UnpricedEquivalent: 3}) {
		t.Fatalf("retry after rollback = %+v", res.Summary)
	}
}

func TestRollupPrune(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	const day = 24 * time.Hour
	old := epoch.Add(-11 * day)
	rows := []Row{
		{Log: bifrost.Log{ID: "expired", Timestamp: old, Status: "success"}},
		{Log: bifrost.Log{ID: "extended", Timestamp: epoch.Add(-10 * day), Status: "success"}},
		{Log: bifrost.Log{ID: "floor", Timestamp: epoch.Add(-8 * day), Status: "success"}},
	}
	must(t, s.Ingest(ctx, rows))
	_, err := s.db.ExecContext(ctx, "UPDATE seen SET ts = CASE id WHEN 'expired' THEN ? ELSE ? END",
		epoch.Add(-16*time.Minute).Unix(), epoch.Add(-14*time.Minute).Unix())
	must(t, err)
	must(t, s.Prune(ctx, epoch, 9))
	res, err := s.Query(ctx, old, epoch, 0, nil)
	must(t, err)
	if res.Summary.Requests != 2 {
		t.Fatalf("extended retention kept %d requests, want 2", res.Summary.Requests)
	}
	must(t, s.Prune(ctx, epoch, 3))
	res, err = s.Query(ctx, old, epoch, 0, nil)
	must(t, err)
	if res.Summary.Requests != 1 {
		t.Fatalf("minimum retention kept %d requests, want 1", res.Summary.Requests)
	}
	var seen int
	must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM seen").Scan(&seen))
	if seen != 2 {
		t.Errorf("seen count = %d, want 2", seen)
	}
}

func TestRollupSchemaRebuild(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "stats ?.db")
	s := openTestStore(t, path)
	rows := []Row{{Log: bifrost.Log{ID: "row", Timestamp: epoch, Status: "success"}}}
	must(t, s.IngestPage(ctx, rows, "backfill", Cursor{Timestamp: epoch, ID: "row"}))
	_, err := s.db.ExecContext(ctx, "CREATE TABLE obsolete (foo); PRAGMA user_version = 42")
	must(t, err)
	must(t, s.Close())
	s = openTestStore(t, path)
	var version, obsolete, minutes, seen, busyTimeout int
	var journal string
	must(t, s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
	must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name = 'obsolete'").Scan(&obsolete))
	must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM minute").Scan(&minutes))
	must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM seen").Scan(&seen))
	if version != schemaVersion || obsolete != 0 || minutes != 0 || seen != 0 {
		t.Fatalf("rebuild schema: version=%d obsolete=%d minutes=%d seen=%d", version, obsolete, minutes, seen)
	}
	must(t, s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal))
	must(t, s.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout))
	if journal != "wal" || busyTimeout <= 0 || s.db.Stats().MaxOpenConnections != 1 {
		t.Fatalf("expected WAL, busy timeout and one connection; got %s, %dms, %d", journal, busyTimeout, s.db.Stats().MaxOpenConnections)
	}
	pos, err := s.Cursor(ctx, "backfill")
	must(t, err)
	if pos != (Cursor{}) {
		t.Fatalf("rebuild kept cursor %+v", pos)
	}
	must(t, s.Ingest(ctx, rows))
	res, err := s.Query(ctx, epoch, epoch, 60, nil)
	must(t, err)
	if res.Summary.Requests != 1 {
		t.Fatalf("backfill after rebuild: %+v", res.Summary)
	}
}

func TestSchemaBumpRebuilds(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "stats-v1.db")
	db, err := sql.Open("sqlite", path)
	must(t, err)
	_, err = db.ExecContext(ctx, `
CREATE TABLE minute (
    bucket_unix_min INTEGER NOT NULL,
    provider TEXT NOT NULL, model TEXT NOT NULL, vk_id TEXT NOT NULL, rule_id TEXT NOT NULL, key_id TEXT NOT NULL, fallback INTEGER NOT NULL,
    requests INTEGER NOT NULL, errors INTEGER NOT NULL, cancelled INTEGER NOT NULL,
    prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL, total_tokens INTEGER NOT NULL,
    cost_usd REAL NOT NULL, positive_cost_usd REAL NOT NULL, lat BLOB NOT NULL,
    PRIMARY KEY (bucket_unix_min, provider, model, vk_id, rule_id, key_id, fallback)
) WITHOUT ROWID;
CREATE TABLE seen (id TEXT PRIMARY KEY, ts INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE cursor (name TEXT PRIMARY KEY, ts TEXT NOT NULL, id TEXT NOT NULL) WITHOUT ROWID;
INSERT INTO minute VALUES (1, 'p', 'm', '', '', '', 0, 5, 0, 0, 10, 5, 15, 1.0, 1.0, X'');
INSERT INTO seen VALUES ('old-row', 100);
INSERT INTO cursor VALUES ('request-log', '2026-01-01T00:00:00Z', 'old-row');
PRAGMA user_version = 1;`)
	must(t, err)
	must(t, db.Close())

	s := openTestStore(t, path)
	var version, minutes, seen int
	must(t, s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
	must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM minute").Scan(&minutes))
	must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM seen").Scan(&seen))
	if version != schemaVersion || minutes != 0 || seen != 0 {
		t.Fatalf("v1 rebuild: version=%d minutes=%d seen=%d, want %d/0/0", version, minutes, seen, schemaVersion)
	}
	pos, err := s.Cursor(ctx, feedCursor)
	must(t, err)
	if pos != (Cursor{}) {
		t.Fatalf("v1 rebuild kept cursor %+v", pos)
	}
}

func TestIngestCostSums(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	rows := []Row{
		{
			Log: bifrost.Log{
				ID: "1", Timestamp: epoch, Provider: "up-a", Model: "gpt-x1", Status: "success",
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 1000, CompletionTokens: 200, TotalTokens: 1200,
					PromptTokensDetails: &struct {
						CachedReadTokens  int64 `json:"cached_read_tokens"`
						CachedWriteTokens int64 `json:"cached_write_tokens"`
					}{CachedReadTokens: 100, CachedWriteTokens: 20},
				},
			},
			Cost: store.RequestCost{
				ActualUSD: new(1.0), EquivalentUSD: new(3.0),
				ActualState: "exact", EquivalentState: "exact",
			},
		},
		{
			Log: bifrost.Log{
				ID: "2", Timestamp: epoch, Provider: "up-a", Model: "gpt-x1", Status: "success",
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 500, CompletionTokens: 100, TotalTokens: 600,
					PromptTokensDetails: &struct {
						CachedReadTokens  int64 `json:"cached_read_tokens"`
						CachedWriteTokens int64 `json:"cached_write_tokens"`
					}{CachedReadTokens: 50, CachedWriteTokens: 10},
				},
			},
			Cost: store.RequestCost{
				ActualUSD: nil, EquivalentUSD: new(2.0),
				ActualState: "unpriced", EquivalentState: "exact",
			},
		},
		{
			Log: bifrost.Log{
				ID: "3", Timestamp: epoch, Provider: "up-a", Model: "gpt-x1", Status: "success",
				TokenUsage: &bifrost.TokenUsage{PromptTokens: 300, CompletionTokens: 50, TotalTokens: 350},
			},
			Cost: store.RequestCost{
				ActualUSD: new(0.5), EquivalentUSD: nil,
				ActualState: "estimated", EquivalentState: "unpriced",
			},
		},
	}
	must(t, s.Ingest(ctx, rows))

	res, err := s.Query(ctx, epoch, epoch, 60, nil)
	must(t, err)
	got := res.Summary
	if got.Requests != 3 ||
		math.Abs(got.ActualUSD-1.5) > 1e-12 ||
		math.Abs(got.EquivalentUSD-5.0) > 1e-12 ||
		math.Abs(got.SavingUSD-2.0) > 1e-12 ||
		got.UnpricedActual != 1 || got.UnpricedEquivalent != 1 ||
		got.CacheReadTokens != 150 || got.CacheWriteTokens != 30 {
		t.Fatalf("summary = %+v", got)
	}
	if len(res.Series) != 1 || res.Series[0].Summary != got {
		t.Fatalf("series[0] = %+v, want %+v", res.Series, got)
	}
}

func TestTokenMix(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	rows := []Row{
		{
			Log: bifrost.Log{
				ID: "1", Timestamp: epoch, Provider: "up-a", Model: "m1", RoutingRuleID: new("r1"), Status: "success",
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 1000, CompletionTokens: 200, TotalTokens: 1200,
					PromptTokensDetails: &struct {
						CachedReadTokens  int64 `json:"cached_read_tokens"`
						CachedWriteTokens int64 `json:"cached_write_tokens"`
					}{CachedReadTokens: 600, CachedWriteTokens: 100},
				},
			},
		},
		{
			Log: bifrost.Log{
				ID: "2", Timestamp: epoch.Add(time.Minute), Provider: "up-a", Model: "m1", RoutingRuleID: new("r1"), Status: "success",
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 500, CompletionTokens: 100, TotalTokens: 600,
					PromptTokensDetails: &struct {
						CachedReadTokens  int64 `json:"cached_read_tokens"`
						CachedWriteTokens int64 `json:"cached_write_tokens"`
					}{CachedReadTokens: 200, CachedWriteTokens: 0},
				},
			},
		},
		{
			Log: bifrost.Log{
				ID: "3", Timestamp: epoch, Provider: "up-a", Model: "m1", RoutingRuleID: new("r2"), Status: "success",
				TokenUsage: &bifrost.TokenUsage{
					PromptTokens: 900, CompletionTokens: 400, TotalTokens: 1300,
					PromptTokensDetails: &struct {
						CachedReadTokens  int64 `json:"cached_read_tokens"`
						CachedWriteTokens int64 `json:"cached_write_tokens"`
					}{CachedReadTokens: 100, CachedWriteTokens: 50},
				},
			},
		},
	}
	must(t, s.Ingest(ctx, rows))

	gotR1, err := s.TokenMix(ctx, epoch, epoch.Add(time.Minute), func(d Dimensions) bool { return d.RoutingRuleID == "r1" })
	must(t, err)
	wantR1 := Mix{Requests: 2, Input: 600, Output: 300, CacheRead: 800}
	if gotR1 != wantR1 {
		t.Fatalf("TokenMix(r1) = %+v, want %+v", gotR1, wantR1)
	}

	gotAll, err := s.TokenMix(ctx, epoch, epoch.Add(time.Minute), nil)
	must(t, err)
	wantAll := Mix{Requests: 3, Input: 1350, Output: 700, CacheRead: 900}
	if gotAll != wantAll {
		t.Fatalf("TokenMix(all) = %+v, want %+v", gotAll, wantAll)
	}
}

func TestSettleActualCost(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	rows := []Row{
		{
			Log: bifrost.Log{
				ID: "unp-eq", Timestamp: epoch, Provider: "sp", Model: "m1",
				VirtualKeyID: new("vk1"), RoutingRuleID: new("r1"), SelectedKeyID: "k1",
				Status: "success",
			},
			Cost: store.RequestCost{
				ActualUSD: nil, EquivalentUSD: new(0.010),
				ActualState: "unpriced", EquivalentState: "exact",
			},
		},
		{
			Log: bifrost.Log{
				ID: "unp-no-eq", Timestamp: epoch, Provider: "sp", Model: "m1",
				VirtualKeyID: new("vk1"), RoutingRuleID: new("r1"), SelectedKeyID: "k1",
				Status: "success",
			},
			Cost: store.RequestCost{
				ActualUSD: nil, EquivalentUSD: nil,
				ActualState: "unpriced", EquivalentState: "unpriced",
			},
		},
		{
			Log: bifrost.Log{
				ID: "priced", Timestamp: epoch, Provider: "sp", Model: "m1",
				VirtualKeyID: new("vk1"), RoutingRuleID: new("r1"), SelectedKeyID: "k1",
				Status: "success",
			},
			Cost: store.RequestCost{
				ActualUSD: new(0.002), EquivalentUSD: new(0.005),
				ActualState: "exact", EquivalentState: "exact",
			},
		},
	}
	must(t, s.Ingest(ctx, rows))

	// Settle unp-eq with 0.004 -> saving delta 0.006.
	must(t, s.SettleActualCost(ctx, "unp-eq", 0.004))
	// Repeat is idempotent (no-op).
	must(t, s.SettleActualCost(ctx, "unp-eq", 0.004))
	// Unknown or already-priced row is a no-op.
	must(t, s.SettleActualCost(ctx, "missing", 1.0))
	must(t, s.SettleActualCost(ctx, "priced", 1.0))
	// Settle unp-no-eq with 0.003 -> saving delta 0.
	must(t, s.SettleActualCost(ctx, "unp-no-eq", 0.003))

	res, err := s.Query(ctx, epoch, epoch, 60, nil)
	must(t, err)
	got := res.Summary
	if got.Requests != 3 || got.UnpricedActual != 0 || got.UnpricedEquivalent != 1 {
		t.Fatalf("counts = (req:%d, unpA:%d, unpE:%d), want (3, 0, 1)", got.Requests, got.UnpricedActual, got.UnpricedEquivalent)
	}
	if math.Abs(got.ActualUSD-0.009) > 1e-12 || math.Abs(got.EquivalentUSD-0.015) > 1e-12 || math.Abs(got.SavingUSD-0.009) > 1e-12 {
		t.Fatalf("sums = (actual:%v, equiv:%v, saving:%v), want (0.009, 0.015, 0.009)", got.ActualUSD, got.EquivalentUSD, got.SavingUSD)
	}

	// Prune removes expired unpriced_cost rows.
	old := epoch.Add(-11 * 24 * time.Hour)
	must(t, s.Ingest(ctx, []Row{{
		Log:  bifrost.Log{ID: "old-unp", Timestamp: old, Provider: "sp", Model: "m1", Status: "success"},
		Cost: store.RequestCost{ActualUSD: nil, EquivalentUSD: new(0.01)},
	}}))
	must(t, s.Prune(ctx, epoch, 3))
	var rem int
	must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM unpriced_cost").Scan(&rem))
	if rem != 0 {
		t.Fatalf("unpriced_cost count after prune = %d, want 0", rem)
	}
}

func TestSettleActualCostBeforeIngest(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))

	// Settlement arrives before ingestRows runs for row "race-1".
	must(t, s.SettleActualCost(ctx, "race-1", 0.002))

	must(t, s.Ingest(ctx, []Row{{
		Log:  bifrost.Log{ID: "race-1", Timestamp: epoch, Provider: "sp", Model: "m1", Status: "success"},
		Cost: store.RequestCost{ActualUSD: nil, EquivalentUSD: new(0.01)},
	}}))

	res, err := s.Query(ctx, epoch, epoch, 60, nil)
	must(t, err)
	got := res.Summary
	if got.Requests != 1 || got.UnpricedActual != 0 || math.Abs(got.ActualUSD-0.002) > 1e-12 || math.Abs(got.SavingUSD-0.008) > 1e-12 {
		t.Fatalf("summary after pre-ingest settle = %+v, want actual=0.002 saving=0.008 unpriced_actual=0", got)
	}
	var pending int
	must(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM pending_settle").Scan(&pending))
	if pending != 0 {
		t.Fatalf("pending_settle count after ingest = %d, want 0", pending)
	}
}

func TestKeyUsage(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	now := epoch.Add(5 * 24 * time.Hour)
	tRecent := now.Add(-2 * time.Hour)
	tOld := now.Add(-3 * 24 * time.Hour)
	must(t, s.Ingest(ctx, []Row{
		{Log: bifrost.Log{ID: "r1", Timestamp: tRecent, Provider: "up", Model: "m1", SelectedKeyID: "k1", Status: "success"}},
		{Log: bifrost.Log{ID: "r2", Timestamp: tOld, Provider: "up", Model: "m1", SelectedKeyID: "k1", Status: "success"}},
		{Log: bifrost.Log{ID: "r3", Timestamp: tOld, Provider: "up", Model: "m1", SelectedKeyID: "k-old", Status: "success"}},
		{Log: bifrost.Log{ID: "r4", Timestamp: now.Add(-time.Hour), Provider: "up", Model: "m1", SelectedKeyID: "", Status: "success"}},
	}))
	got, err := s.KeyUsage(ctx, now)
	must(t, err)
	if _, hasEmpty := got[""]; hasEmpty {
		t.Errorf("empty key_id included: %+v", got)
	}
	if u := got["k1"]; u.Served24h != 1 || !u.LastUsed.Equal(tRecent.Truncate(time.Minute)) {
		t.Errorf("k1 = %+v, want Served24h=1 LastUsed=%v", u, tRecent.Truncate(time.Minute))
	}
	if u := got["k-old"]; u.Served24h != 0 || !u.LastUsed.Equal(tOld.Truncate(time.Minute)) {
		t.Errorf("k-old = %+v, want Served24h=0 LastUsed=%v", u, tOld.Truncate(time.Minute))
	}
}

func TestSummaryErrorsEqualsSumOfSeriesWithCancelled(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))
	rows := []Row{
		{Log: bifrost.Log{ID: "s1", Timestamp: epoch, Provider: "sp", Model: "m1", Status: "success", Latency: new(120.0)}},
		{Log: bifrost.Log{ID: "c1", Timestamp: epoch.Add(time.Minute), Provider: "sp", Model: "m1", Status: "cancelled"}},
		{Log: bifrost.Log{ID: "c2", Timestamp: epoch.Add(2 * time.Minute), Provider: "sp", Model: "m2", Status: "cancelled"}},
		{Log: bifrost.Log{ID: "e1", Timestamp: epoch.Add(3 * time.Minute), Provider: "sp", Model: "m2", Status: "error"}},
	}
	must(t, s.Ingest(t.Context(), rows))

	res, err := s.Query(t.Context(), epoch, epoch.Add(5*time.Minute), 60,
		func(d Dimensions) bool { return d.Provider == "sp" },
		func(d Dimensions) bool { return d.Model == "m1" },
		func(d Dimensions) bool { return d.Model == "m2" },
	)
	must(t, err)

	var seriesErrors, groupErrors int64
	for _, pt := range res.Series {
		seriesErrors += pt.Errors
	}
	for _, g := range res.Groups {
		groupErrors += g.Errors
	}
	if res.Summary.Requests != 4 || res.Summary.Errors != 1 {
		t.Fatalf("summary = %+v, want Requests=4 Errors=1 (cancelled excluded)", res.Summary)
	}
	if seriesErrors != res.Summary.Errors {
		t.Errorf("sum(series.Errors) = %d, summary.Errors = %d", seriesErrors, res.Summary.Errors)
	}
	if groupErrors != res.Summary.Errors {
		t.Errorf("sum(groups.Errors) = %d, summary.Errors = %d", groupErrors, res.Summary.Errors)
	}
	if res.Groups[0].Errors != 0 || res.Groups[1].Errors != 1 {
		t.Errorf("groups errors = [%d, %d], want [0, 1]", res.Groups[0].Errors, res.Groups[1].Errors)
	}
}

func BenchmarkRollupQuery7d(b *testing.B) {
	s := openTestStore(b, filepath.Join(b.TempDir(), "stats.db"))
	const days, minutesPerDay, rowsPerMinute = 7, 24 * 60, 35
	providers, models, keys := []string{"a", "b", "c"}, []string{"m1", "m2", "m3"}, []string{"v1", "v2"}
	usage := &bifrost.TokenUsage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30}
	rows := make([]Row, minutesPerDay*rowsPerMinute)
	for day := range days {
		for i := range rows {
			d := i % 6
			rows[i] = Row{
				Log: bifrost.Log{
					ID: strconv.Itoa(day*len(rows) + i), Timestamp: epoch.Add(time.Duration(day*minutesPerDay+i/rowsPerMinute) * time.Minute),
					Provider: providers[d/2], Model: models[d%3], VirtualKeyID: &keys[d%2], SelectedKeyID: keys[d%2],
					Status: "success", Latency: new(float64(100 + (i%35)*40)), TokenUsage: usage,
				},
				Cost: store.RequestCost{ActualUSD: new(.002), EquivalentUSD: new(.004)},
			}
		}
		must(b, s.Ingest(b.Context(), rows))
	}
	to := epoch.Add(days*24*time.Hour - time.Nanosecond)
	b.ReportAllocs()
	for b.Loop() {
		res, err := s.Query(b.Context(), epoch, to, 86400, nil,
			func(d Dimensions) bool { return d.Provider == "a" },
			func(d Dimensions) bool { return d.Provider == "b" },
			func(d Dimensions) bool { return d.Provider == "c" })
		must(b, err)
		if res.Summary.Requests != days*minutesPerDay*rowsPerMinute || len(res.Series) != days || res.Summary.LatencyP95Ms == nil {
			b.Fatal("incomplete result")
		}
	}
}
