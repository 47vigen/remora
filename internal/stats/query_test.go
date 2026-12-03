package stats

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/engine/bifrost"
)

func usageWithCache(prompt, completion, cacheRead, cacheWrite int64) *bifrost.TokenUsage {
	u := &bifrost.TokenUsage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      prompt + completion,
	}
	if cacheRead != 0 || cacheWrite != 0 {
		u.PromptTokensDetails = &struct {
			CachedReadTokens  int64 `json:"cached_read_tokens"`
			CachedWriteTokens int64 `json:"cached_write_tokens"`
		}{
			CachedReadTokens:  cacheRead,
			CachedWriteTokens: cacheWrite,
		}
	}
	return u
}

func TestTokensByRule(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "stats.db"))

	since := epoch.Add(10 * time.Minute)
	rows := []Row{
		// Outside the window (before since): must be excluded.
		{
			Log: bifrost.Log{
				ID: "old-r1", Timestamp: epoch.Add(9 * time.Minute),
				Provider: "p", Model: "m", RoutingRuleID: new("r1"), Status: "success",
				TokenUsage: usageWithCache(1000, 500, 200, 0),
			},
		},
		// Inside the window, minute 1: rule r1 (with cache read + write excluded from Input).
		{
			Log: bifrost.Log{
				ID: "in1-r1", Timestamp: since,
				Provider: "p", Model: "m", RoutingRuleID: new("r1"), Status: "success",
				TokenUsage: usageWithCache(500, 100, 150, 50),
			},
		},
		// Inside the window, minute 2: rule r1 (different provider/model, still grouped by r1).
		{
			Log: bifrost.Log{
				ID: "in2-r1", Timestamp: since.Add(2 * time.Minute),
				Provider: "q", Model: "m2", RoutingRuleID: new("r1"), Status: "success",
				TokenUsage: usageWithCache(200, 80, 50, 0),
			},
		},
		// Inside the window, minute 1: rule r2 (cache tokens exceed prompt -> Input clamps at 0).
		{
			Log: bifrost.Log{
				ID: "in1-r2", Timestamp: since.Add(time.Minute),
				Provider: "p", Model: "m", RoutingRuleID: new("r2"), Status: "success",
				TokenUsage: usageWithCache(100, 40, 120, 0),
			},
		},
		// Inside the window, empty rule_id: must be excluded.
		{
			Log: bifrost.Log{
				ID: "no-rule", Timestamp: since.Add(time.Minute),
				Provider: "p", Model: "m", RoutingRuleID: nil, Status: "success",
				TokenUsage: usageWithCache(999, 999, 0, 0),
			},
		},
	}
	must(t, s.Ingest(ctx, rows))

	got, err := s.TokensByRule(ctx, since)
	must(t, err)

	wantR1 := Mix{Requests: 2, Input: (500 - 150 - 50) + (200 - 50), Output: 180, CacheRead: 200}
	wantR2 := Mix{Requests: 1, Input: 0, Output: 40, CacheRead: 120}
	if len(got) != 2 {
		t.Fatalf("len(TokensByRule) = %d (%+v), want 2", len(got), got)
	}
	if got["r1"] != wantR1 {
		t.Errorf("got[r1] = %+v, want %+v", got["r1"], wantR1)
	}
	if got["r2"] != wantR2 {
		t.Errorf("got[r2] = %+v, want %+v", got["r2"], wantR2)
	}
}
