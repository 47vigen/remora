package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/stats"
)

// engineWords must never reach a user in any log or error text.
var engineWords = []string{"bifrost", "cliproxy", "cli proxy", "remora-oauth", "sk-bf-"}

func assertNoEngineWords(t *testing.T, what, s string) {
	t.Helper()
	low := strings.ToLower(s)
	for _, w := range engineWords {
		if strings.Contains(low, w) {
			t.Errorf("%s = %q contains %q", what, s, w)
		}
	}
}

func TestScrub(t *testing.T) {
	const persian = "درخواست\u200cها رد شد: سلام\u200cدنیا"
	cases := []struct{ in, want string }{
		{"bifrost: provider cliproxyapi returned 429", "gateway: provider oauth engine returned 429"},
		{"key sk-bf-abc123 invalid", "key [redacted] invalid"},
		{"Bifrost via CLIProxyAPI and CLI Proxy API and cliproxy", "gateway via oauth engine and oauth engine and oauth engine"},
		{"dial tcp 127.0.0.1:18317: connection refused", "dial tcp upstream: connection refused"},
		{"get http://localhost:8080/v1/models", "get http://upstream/v1/models"},
		{"model remora-oauth/codex/gpt-x is cooling", "model codex/gpt-x is cooling"},
		{"provider remora-oauth failed with key remora-oauth-key", "provider oauth engine failed with key [redacted]"},
		{persian, persian},
	}
	for _, c := range cases {
		got := Scrub(c.in)
		if got != c.want {
			t.Errorf("Scrub(%q) = %q, want %q", c.in, got, c.want)
		}
		assertNoEngineWords(t, "Scrub", got)
	}
	if got := Scrub(persian); got != persian || !strings.Contains(got, "\u200c") {
		t.Errorf("Persian text changed: % x", got)
	}
}

func ptr[T any](v T) *T { return &v }

func errDetails(msg string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"status_code": 429, "error": map[string]any{"message": msg}})
	return b
}

func TestToEntry(t *testing.T) {
	names := &fakeNames{
		keys:    map[string]string{"svc": "vk1"},
		rules:   map[string]string{"fast": "r1"},
		targets: map[[2]string]alias.Target{{"oauth-internal", "codex/gpt-x"}: {Provider: "codex", Model: "gpt-x"}},
	}
	s := New(Deps{Names: names})
	ctx := context.Background()
	ts := time.Date(2026, 10, 14, 9, 30, 0, 0, time.UTC)

	root := bifrost.Log{
		ID: "r", Timestamp: ts, Provider: "oauth-internal", Model: "codex/gpt-x", Status: "error",
		VirtualKeyID: ptr("vk1"), RoutingRuleID: ptr("r1"), Latency: ptr(812.6), Cost: ptr(0.5), Stream: true,
		TokenUsage:   &bifrost.TokenUsage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7},
		ErrorDetails: errDetails("bifrost: rate limited"),
	}
	e := s.toEntry(ctx, root, "", nil)
	if e.Id != "r" || e.ParentId != nil || e.Attempt != 0 || !e.Time.Equal(ts) || e.Key == nil || *e.Key != "svc" ||
		e.Alias == nil || *e.Alias != "fast" || e.Provider != "codex" || e.Model != "gpt-x" || e.Status != "error" ||
		e.LatencyMs == nil || *e.LatencyMs != 813 || e.CostUsd != nil || e.ActualCostUsd != nil || !e.Stream ||
		e.Tokens.Prompt != 3 || e.Tokens.Completion != 4 || e.Tokens.Total != 7 ||
		e.Error == nil || *e.Error != "gateway: rate limited" {
		t.Fatalf("root entry = %+v", e)
	}

	child := bifrost.Log{
		ID: "c1", ParentRequestID: ptr("r"), FallbackIndex: 1, Timestamp: ts, Provider: "openrouter", Model: "m",
		Status: "success",
	}
	e = s.toEntry(ctx, child, "fast", nil)
	if e.ParentId == nil || *e.ParentId != "r" || e.Attempt != 1 || e.Alias == nil || *e.Alias != "fast" ||
		e.Key != nil || e.Error != nil || e.Provider != "openrouter" || e.Model != "m" || e.LatencyMs != nil {
		t.Fatalf("child entry = %+v", e)
	}
	// A routing rule that is not an alias (the OAuth engine's own rules) names no alias.
	child.RoutingRuleID = ptr("internal-rule")
	if e := s.toEntry(ctx, child, "", nil); e.Alias != nil {
		t.Fatalf("alias for an internal rule = %q", *e.Alias)
	}
}

func TestToEntryNeverLeaksEngineProvider(t *testing.T) {
	s := New(Deps{Names: &fakeNames{}})
	row := bifrost.Log{
		ID: "r", ParentRequestID: ptr("p"), Timestamp: time.Now(), Provider: bifrost.OAuthProvider,
		Model: "codex/gpt-x", Status: "error", VirtualKeyID: ptr("sk-bf-internal"), RoutingRuleID: ptr("remora-oauth-codex"),
		ErrorDetails: errDetails("bifrost: provider remora-oauth via cliproxyapi at 127.0.0.1:18317 refused key sk-bf-xyz"),
	}
	e := s.toEntry(context.Background(), row, "", nil)
	if e.Provider != "codex" || e.Model != "gpt-x" {
		t.Errorf("target = %s/%s, want codex/gpt-x", e.Provider, e.Model)
	}
	var walk func(path string, v reflect.Value)
	walk = func(path string, v reflect.Value) {
		switch v.Kind() {
		case reflect.Pointer:
			if !v.IsNil() {
				walk(path, v.Elem())
			}
		case reflect.Struct:
			for i := range v.NumField() {
				walk(path+"."+v.Type().Field(i).Name, v.Field(i))
			}
		case reflect.String:
			assertNoEngineWords(t, path, v.String())
		default:
		}
	}
	walk("LogEntry", reflect.ValueOf(e))
	b, _ := json.Marshal(e)
	assertNoEngineWords(t, "json", string(b))
}

func TestToFilter(t *testing.T) {
	names := &fakeNames{keys: map[string]string{"k1": "vk1"}, rules: map[string]string{"fast": "r1"}}
	s := New(Deps{Names: names})
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	ctx := context.Background()

	from, to := now.Add(-2*time.Hour), now.Add(-time.Hour)
	status := gen.ListLogsParamsStatus("error")
	f, err := s.toFilter(ctx, gen.ListLogsParams{
		Key: ptr("k1"), Alias: ptr("fast"), Provider: ptr("or"), Model: ptr("or/a"), Status: &status,
		From: &from, To: &to, Q: ptr("x"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.VirtualKeyIDs, []string{"vk1"}) || !slices.Equal(f.RoutingRuleIDs, []string{"r1"}) ||
		!slices.Equal(f.Providers, []string{"fd-or"}) || !slices.Equal(f.Models, []string{"fd-or/a"}) ||
		!slices.Equal(f.Status, []string{"error"}) || !f.Start.Equal(from) || !f.End.Equal(to) || f.ContentSearch != "x" {
		t.Fatalf("filter = %+v", f)
	}

	f, err = s.toFilter(ctx, gen.ListLogsParams{})
	if err != nil || !f.End.Equal(now) || !f.Start.Equal(now.Add(-24*time.Hour)) || f.VirtualKeyIDs != nil ||
		f.Providers != nil || f.Status != nil {
		t.Fatalf("default filter = %+v, %v", f, err)
	}

	for _, p := range []gen.ListLogsParams{{Key: ptr("nope")}, {Alias: ptr("nope")}} {
		if _, err := s.toFilter(ctx, p); !errors.Is(err, errNoMatch) {
			t.Errorf("toFilter(%+v) = %v, want errNoMatch", p, err)
		}
	}
	if _, err := s.toFilter(ctx, gen.ListLogsParams{From: &to, To: &from}); err == nil {
		t.Error("from after to accepted")
	}
}

func TestTranslateUnknownProviderModelErrorInLogDetail(t *testing.T) {
	env := newTestEnv(t)
	env.logs.add(bifrost.Log{
		ID: "blocked", Provider: bifrost.OAuthProvider, Model: "codex/missing", Status: "error",
		ErrorDetails: errDetails("Model 'codex/missing' is not allowed for virtual key 'remora:key:fixture'"),
	})
	detail, raw := getLogDetail(t, env, "blocked")
	const want = "Model `codex/missing` is not offered by provider `codex`"
	if deref(detail.Error) != want || strings.Contains(raw, "virtual key") || strings.Contains(raw, "remora:key:") {
		t.Fatal("log detail did not translate the model error")
	}
}

func TestToFilterSubscriptionBoundsQuery(t *testing.T) {
	logs := &fakeLogs{models: []string{"codex/gpt-5", "codex/o3", "grok/g1"}}
	s := New(Deps{Names: NewNames(nil), Logs: logs})
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	ctx := context.Background()

	f, err := s.toFilter(ctx, gen.ListLogsParams{Provider: ptr("codex")})
	if err != nil {
		t.Fatal(err)
	}
	wantProviders := []string{bifrost.OAuthProvider, "codex"}
	wantStatus := []string{"success", "error", "processing", "cancelled"}
	wantModels := []string{"codex/gpt-5", "codex/o3"}
	if !slices.Equal(f.Providers, wantProviders) || !slices.Equal(f.Status, wantStatus) || !slices.Equal(f.Models, wantModels) {
		t.Fatalf("subscription filter without status = %+v, want providers %v status %v models %v", f, wantProviders, wantStatus, wantModels)
	}

	errStatus := gen.ListLogsParamsStatus("error")
	f, err = s.toFilter(ctx, gen.ListLogsParams{Provider: ptr("codex"), Status: &errStatus})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.Status, []string{"error"}) || !slices.Equal(f.Models, wantModels) {
		t.Fatalf("subscription filter with explicit status = %+v, want status [error] models %v", f, wantModels)
	}

	f, err = s.toFilter(ctx, gen.ListLogsParams{Provider: ptr("up-a")})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.Providers, []string{"up-a"}) || f.Status != nil || f.Models != nil {
		t.Fatalf("api-key provider filter = %+v, want providers [up-a] and nil status/models", f)
	}
}

func TestSubscriptionModelsCached(t *testing.T) {
	env := newTestEnv(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	env.server.now = func() time.Time { return now }
	env.logs.models = []string{"codex/gpt-5"}

	for i := range 2 {
		if code, body := env.do(t, env.client, http.MethodGet, "/api/logs?provider=codex", ""); code != http.StatusOK {
			t.Fatalf("call %d = %d %s", i, code, body)
		}
		now = now.Add(30 * time.Second)
	}
	if n := env.logs.modelCallCount("codex/"); n != 1 {
		t.Fatalf("codex LogModels calls within 60s = %d, want 1", n)
	}

	// Mutating a returned slice must not corrupt the cached entry.
	got1, err := env.server.subscriptionModels(context.Background(), "codex", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got1[0] = "mutated"
	got2, err := env.server.subscriptionModels(context.Background(), "codex", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got2, []string{"codex/gpt-5"}) {
		t.Fatalf("cached slice mutated: got %v, want [codex/gpt-5]", got2)
	}

	// Advancing past the 60s TTL refreshes from LogModels.
	now = now.Add(31 * time.Second)
	if code, body := env.do(t, env.client, http.MethodGet, "/api/logs?provider=codex", ""); code != http.StatusOK {
		t.Fatalf("refresh call = %d %s", code, body)
	}
	if n := env.logs.modelCallCount("codex/"); n != 2 {
		t.Fatalf("codex LogModels calls after >60s = %d, want 2", n)
	}

	// Empty subscription provider is cached within 60s and expires after 60s.
	if code, body := env.do(t, env.client, http.MethodGet, "/api/logs?provider=grok", ""); code != http.StatusOK {
		t.Fatalf("empty grok call 1 = %d %s", code, body)
	}
	now = now.Add(30 * time.Second)
	if code, body := env.do(t, env.client, http.MethodGet, "/api/logs?provider=grok", ""); code != http.StatusOK {
		t.Fatalf("empty grok call 2 = %d %s", code, body)
	}
	if n := env.logs.modelCallCount("grok/"); n != 1 {
		t.Fatalf("empty grok LogModels calls within 60s = %d, want 1", n)
	}
	now = now.Add(31 * time.Second)
	if code, body := env.do(t, env.client, http.MethodGet, "/api/logs?provider=grok", ""); code != http.StatusOK {
		t.Fatalf("empty grok call 3 = %d %s", code, body)
	}
	if n := env.logs.modelCallCount("grok/"); n != 2 {
		t.Fatalf("empty grok LogModels calls after >60s = %d, want 2", n)
	}

	// Errors from LogModels are never cached.
	env.logs.setModelsErr(errors.New("engine down"))
	if code, body := env.do(t, env.client, http.MethodGet, "/api/logs?provider=antigravity", ""); code != http.StatusBadGateway {
		t.Fatalf("error call = %d %s, want 502", code, body)
	}
	env.logs.setModelsErr(nil)
	if code, body := env.do(t, env.client, http.MethodGet, "/api/logs?provider=antigravity", ""); code != http.StatusOK {
		t.Fatalf("recovery call = %d %s", code, body)
	}
	if n := env.logs.modelCallCount("antigravity/"); n != 2 {
		t.Fatalf("antigravity LogModels calls across error+recovery = %d, want 2", n)
	}
}

type coveredStats struct {
	*stats.Store
	from, through time.Time
	active        []string
	ok            bool
}

func (c *coveredStats) Coverage() (time.Time, time.Time, []string, bool) {
	return c.from, c.through, c.active, c.ok
}

func TestSubscriptionModelsUsesRollupWhenComplete(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	rollup := openStats(t)
	ingestStats(t, rollup,
		bifrost.Log{Timestamp: now.Add(-10 * time.Minute), Provider: bifrost.OAuthProvider, Model: "codex/gpt-5", Status: "success"},
		bifrost.Log{Timestamp: now.Add(-5 * time.Minute), Provider: bifrost.OAuthProvider, Model: "codex/o3", Status: "error"},
		bifrost.Log{Timestamp: now.Add(-5 * time.Minute), Provider: bifrost.OAuthProvider, Model: "antigravity/g-1", Status: "success"},
	)

	// 1. Partial backfill (Coverage ok=false): must NOT treat a non-empty rollup as complete;
	// must fall back to LogModels so un-backfilled historical models are preserved.
	cs := &coveredStats{Store: rollup, ok: false}
	logs := &fakeLogs{
		models: []string{"codex/gpt-5", "codex/historical"},
		rows: []bifrost.Log{
			{ID: "p1", Timestamp: now.Add(-3 * time.Minute), Provider: bifrost.OAuthProvider, Model: "codex/inflight", Status: "processing"},
			{ID: "s1", Timestamp: now.Add(-500 * time.Millisecond), Provider: bifrost.OAuthProvider, Model: "codex/seam", Status: "success"},
			{ID: "e1", Timestamp: now.Add(-400 * time.Millisecond), Provider: bifrost.OAuthProvider, Model: "codex/seam-err", Status: "error"},
			{ID: "o1", Timestamp: now.Add(-3 * time.Minute), Provider: bifrost.OAuthProvider, Model: "antigravity/inflight", Status: "processing"},
		},
	}
	s := New(Deps{Names: NewNames(nil), Logs: logs, Stats: cs})
	s.now = func() time.Time { return now }

	f, err := s.toFilter(context.Background(), gen.ListLogsParams{Provider: ptr("codex")})
	if err != nil {
		t.Fatal(err)
	}
	if n := logs.modelCallCount("codex/"); n != 1 {
		t.Fatalf("incomplete rollup LogModels calls = %d, want 1", n)
	}
	slices.Sort(f.Models)
	if !slices.Equal(f.Models, []string{"codex/gpt-5", "codex/historical"}) {
		t.Fatalf("incomplete rollup models = %v, want [codex/gpt-5 codex/historical]", f.Models)
	}

	// 2. Complete coverage (backfill done): resolves completed rollup models + active models +
	// in-flight processing rows + unpolled tail seam rows without calling LogModels.
	cs.ok = true
	cs.from = now.AddDate(0, 0, -7)
	cs.through = now.Add(-2 * time.Second)
	cs.active = []string{"codex/just-finished", "antigravity/other"}

	f, err = s.toFilter(context.Background(), gen.ListLogsParams{Provider: ptr("codex")})
	if err != nil {
		t.Fatal(err)
	}
	if n := logs.modelCallCount("codex/"); n != 1 {
		t.Fatalf("complete rollup LogModels calls = %d, want still 1", n)
	}
	wantAll := []string{"codex/gpt-5", "codex/inflight", "codex/just-finished", "codex/o3", "codex/seam", "codex/seam-err"}
	if !slices.Equal(f.Models, wantAll) {
		t.Fatalf("complete rollup models = %v, want %v", f.Models, wantAll)
	}

	// 3. Explicit status=error skips the processing probe while still catching recent seam errors.
	errStatus := gen.ListLogsParamsStatus("error")
	f, err = s.toFilter(context.Background(), gen.ListLogsParams{Provider: ptr("codex"), Status: &errStatus})
	if err != nil {
		t.Fatal(err)
	}
	wantErr := []string{"codex/gpt-5", "codex/just-finished", "codex/o3", "codex/seam-err"}
	if !slices.Equal(f.Models, wantErr) {
		t.Fatalf("error-filtered rollup models = %v, want %v", f.Models, wantErr)
	}

	// 4. Subscription provider with zero rows in covered window returns errNoMatch without calling LogModels.
	if _, err := s.toFilter(context.Background(), gen.ListLogsParams{Provider: ptr("grok")}); !errors.Is(err, errNoMatch) {
		t.Fatalf("empty covered grok err = %v, want errNoMatch", err)
	}
	if n := logs.modelCallCount("grok/"); n != 0 {
		t.Fatalf("empty covered grok LogModels calls = %d, want 0", n)
	}

	// 5. Query starting before coveredFrom falls back to LogModels.
	beforeCoverage := now.AddDate(0, 0, -10)
	logs.models = []string{"grok/ancient"}
	f, err = s.toFilter(context.Background(), gen.ListLogsParams{Provider: ptr("grok"), From: &beforeCoverage})
	if err != nil {
		t.Fatal(err)
	}
	if n := logs.modelCallCount("grok/"); n != 1 {
		t.Fatalf("before-coverage grok LogModels calls = %d, want 1", n)
	}
	if !slices.Equal(f.Models, []string{"grok/ancient"}) {
		t.Fatalf("before-coverage grok models = %v, want [grok/ancient]", f.Models)
	}
}

func TestScrubErrorTextRedactsStoredSecret(t *testing.T) {
	const secret = "upstream-key-123"
	redact := strings.NewReplacer(secret, "[redacted]", "bifrost-secret", "[redacted]").Replace
	s := New(Deps{Names: &fakeNames{}, Redact: redact})
	ctx := context.Background()

	e := s.toEntry(ctx, bifrost.Log{
		ID: "e1", Provider: "openrouter", Model: "m", Status: "error",
		ErrorDetails: errDetails("bifrost: bad key " + secret + " and bifrost-secret"),
	}, "", nil)
	if e.Error == nil || *e.Error != "gateway: bad key [redacted] and [redacted]" {
		t.Fatalf("redacted e.Error = %v, want %q", deref(e.Error), "gateway: bad key [redacted] and [redacted]")
	}

	// Nil Redact keeps existing Scrub behavior.
	sNoRedact := New(Deps{Names: &fakeNames{}})
	e2 := sNoRedact.toEntry(ctx, bifrost.Log{
		ID: "e2", Provider: "openrouter", Model: "m", Status: "error",
		ErrorDetails: errDetails("bifrost: bad key " + secret),
	}, "", nil)
	if e2.Error == nil || *e2.Error != "gateway: bad key "+secret {
		t.Fatalf("nil Redact e.Error = %v, want %q", deref(e2.Error), "gateway: bad key "+secret)
	}
}
