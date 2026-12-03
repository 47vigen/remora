package api

import (
	"encoding/json"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/cost"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/prices"
	"github.com/47vigen/remora/internal/store"
)

type logEntryJSON struct {
	ID         string  `json:"id"`
	ParentID   *string `json:"parent_id"`
	Attempt    int     `json:"attempt"`
	Key        *string `json:"key"`
	KeyName    *string `json:"key_name"`
	StatusCode *int    `json:"status_code"`
	Alias      *string `json:"alias"`
	Provider   string  `json:"provider"`
	Model      string  `json:"model"`
	Status     string  `json:"status"`
	Error      *string `json:"error"`
}

type logDetailJSON struct {
	logEntryJSON
	Request      map[string]json.RawMessage `json:"request"`
	Response     map[string]json.RawMessage `json:"response"`
	FallbackPath []logEntryJSON             `json:"fallback_path"`
}

func TestListLogsFilters(t *testing.T) {
	env := newTestEnv(t)
	env.names.keys = map[string]string{"k1": "vk1"}
	env.names.rules = map[string]string{"fast": "r1"}
	from := time.Date(2026, 10, 14, 8, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)

	code, body := env.do(t, env.client, http.MethodGet, "/api/logs?key=k1&alias=fast&provider=or&model=or/a&status=error"+
		"&from="+from.Format(time.RFC3339)+"&to="+to.Format(time.RFC3339)+"&q=x", "")
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, body)
	}
	f, n := env.logs.lastSearch()
	if n != 1 {
		t.Fatalf("searches = %d", n)
	}
	if !slices.Equal(f.VirtualKeyIDs, []string{"vk1"}) || !slices.Equal(f.RoutingRuleIDs, []string{"r1"}) ||
		!slices.Equal(f.Providers, []string{"fd-or"}) || !slices.Equal(f.Models, []string{"fd-or/a"}) ||
		!slices.Equal(f.Status, []string{"error"}) || f.Start == nil || !f.Start.Equal(from) || f.End == nil ||
		!f.End.Equal(to) || f.ContentSearch != "x" || f.SortBy != "timestamp" || f.Order != "desc" || !f.NoContent {
		t.Fatalf("filter = %+v", f)
	}
}

func TestListLogsUnknownAlias(t *testing.T) {
	env := newTestEnv(t)
	code, body := env.do(t, env.client, http.MethodGet, "/api/logs?alias=nope", "")
	if code != http.StatusOK || strings.TrimSpace(string(body)) != `{"items":[],"total":0}` {
		t.Fatalf("list = %d %s", code, body)
	}
	if _, n := env.logs.lastSearch(); n != 0 {
		t.Fatalf("searched %d times for an unknown alias", n)
	}
	if code, body := env.do(t, env.client, http.MethodGet, "/api/logs?key=nope", ""); code != http.StatusOK ||
		strings.TrimSpace(string(body)) != `{"items":[],"total":0}` {
		t.Fatalf("unknown key = %d %s", code, body)
	}
}

func TestListLogsStatusCodesAndKeyName(t *testing.T) {
	env := newTestEnv(t)
	env.names.keys = map[string]string{"k1": "vk1"}
	now := time.Now().UTC()
	env.logs.add(
		bifrost.Log{
			ID: "rate-limited", Timestamp: now, Status: "error", VirtualKeyID: ptr("vk1"),
			ErrorDetails: json.RawMessage(`{"status_code":429,"error":{"message":"rate limited"}}`),
		},
		bifrost.Log{
			ID: "rejected", Timestamp: now.Add(-time.Second), Status: "error",
			ErrorDetails: json.RawMessage(`{"status_code":403,"error":{"message":"request rejected"}}`),
		},
		bifrost.Log{ID: "no-code", Timestamp: now.Add(-2 * time.Second), Status: "success"},
	)
	code, body := env.do(t, env.client, http.MethodGet, "/api/logs", "")
	var page struct {
		Items []logEntryJSON `json:"items"`
	}
	decode(t, body, &page)
	if code != http.StatusOK || len(page.Items) != 3 {
		t.Fatalf("list = %d %s", code, body)
	}
	for i, want := range []int{429, 403, 0} {
		if got := page.Items[i].StatusCode; deref(got) != want || (want == 0 && got != nil) {
			t.Errorf("%s status_code = %d (present: %t), want %d (omitted if zero)", page.Items[i].ID, deref(got), got != nil, want)
		}
	}
	if deref(page.Items[0].KeyName) != "name-k1" || page.Items[1].KeyName != nil {
		t.Errorf("key names missing or incorrect: %s", body)
	}
	limited, _ := getLogDetail(t, env, "rate-limited")
	if deref(limited.KeyName) != "name-k1" {
		t.Errorf("rate-limited detail key_name = %q, want name-k1", deref(limited.KeyName))
	}
	d, _ := getLogDetail(t, env, "rejected")
	if deref(d.StatusCode) != 403 {
		t.Errorf("rejected detail status_code = %d, want 403", deref(d.StatusCode))
	}
}

func TestListLogsPaging(t *testing.T) {
	env := newTestEnv(t)
	now := time.Now().UTC()
	for i := range 5 {
		env.logs.add(bifrost.Log{
			ID: string(rune('a' + i)), Timestamp: now.Add(time.Duration(i-5) * time.Second), Provider: "or", Model: "m",
			Status: "success",
		})
	}
	code, body := env.do(t, env.client, http.MethodGet, "/api/logs?limit=2&offset=1", "")
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, body)
	}
	f, _ := env.logs.lastSearch()
	if f.Limit != 2 || f.Offset != 1 {
		t.Fatalf("filter paging = %d/%d", f.Limit, f.Offset)
	}
	var page struct {
		Items []logEntryJSON `json:"items"`
		Total int            `json:"total"`
	}
	decode(t, body, &page)
	if page.Total != 5 || len(page.Items) != 2 || page.Items[0].ID != "d" || page.Items[1].ID != "c" {
		t.Fatalf("page = %s", body)
	}

	if code, _ := env.do(t, env.client, http.MethodGet, "/api/logs", ""); code != http.StatusOK {
		t.Fatal(code)
	}
	if f, _ := env.logs.lastSearch(); f.Limit != 50 || f.Offset != 0 {
		t.Fatalf("default paging = %d/%d", f.Limit, f.Offset)
	}
	// Like every list, a limit above 200 is capped.
	if code, body := env.do(t, env.client, http.MethodGet, "/api/logs?limit=500", ""); code != http.StatusOK {
		t.Fatalf("limit 500 = %d %s", code, body)
	}
	if f, _ := env.logs.lastSearch(); f.Limit != 200 {
		t.Fatalf("capped limit = %d", f.Limit)
	}
}

// addFallbackChain adds a request r that failed 429 and fell back twice: c1 failed 402, c2 succeeded.
func addFallbackChain(env *testEnv) {
	env.names.keys = map[string]string{"k1": "vk1"}
	env.names.rules = map[string]string{"fast": "r1"}
	ts := time.Now().UTC()
	env.logs.add(
		bifrost.Log{
			ID: "r", Timestamp: ts, Provider: "or", Model: "a", Status: "error", VirtualKeyID: ptr("vk1"),
			RoutingRuleID: ptr("r1"), ErrorDetails: errDetails("rate limited by bifrost"),
			InputHistory: json.RawMessage(`[{"role":"user","content":"hi"}]`), Params: json.RawMessage(`{"temperature":0.2}`),
		},
		bifrost.Log{
			ID: "c1", ParentRequestID: ptr("r"), FallbackIndex: 1, Timestamp: ts.Add(time.Millisecond), Provider: "or",
			Model: "b", Status: "error", VirtualKeyID: ptr("vk1"), ErrorDetails: errDetails("payment required"),
		},
		bifrost.Log{
			ID: "c2", ParentRequestID: ptr("r"), FallbackIndex: 2, Timestamp: ts.Add(2 * time.Millisecond),
			Provider: bifrost.OAuthProvider, Model: "codex/gpt-x", Status: "success", VirtualKeyID: ptr("vk1"),
			OutputMessage: json.RawMessage(`{"role":"assistant","content":"yo"}`),
		},
	)
}

func getLogDetail(t *testing.T, env *testEnv, id string) (logDetailJSON, string) {
	t.Helper()
	code, body := env.do(t, env.client, http.MethodGet, "/api/logs/"+id, "")
	if code != http.StatusOK {
		t.Fatalf("get %s = %d %s", id, code, body)
	}
	var d logDetailJSON
	decode(t, body, &d)
	return d, string(body)
}

func checkFallbackPath(t *testing.T, d logDetailJSON) {
	t.Helper()
	want := []struct{ id, provider, model, status, err string }{
		{"r", "or", "a", "error", "rate limited by gateway"},
		{"c1", "or", "b", "error", "payment required"},
		{"c2", "codex", "gpt-x", "success", ""},
	}
	if len(d.FallbackPath) != len(want) {
		t.Fatalf("fallback_path = %+v", d.FallbackPath)
	}
	for i, w := range want {
		e := d.FallbackPath[i]
		if e.ID != w.id || e.Attempt != i || e.Provider != w.provider || e.Model != w.model || e.Status != w.status ||
			deref(e.Error) != w.err || deref(e.Alias) != "fast" || deref(e.Key) != "k1" {
			t.Errorf("fallback_path[%d] = %+v (error %q, alias %q), want %+v", i, e, deref(e.Error), deref(e.Alias), w)
		}
	}
}

func TestGetLogFallbackPath(t *testing.T) {
	env := newTestEnv(t)
	addFallbackChain(env)
	d, _ := getLogDetail(t, env, "r")
	if d.ID != "r" || d.Attempt != 0 || deref(d.Alias) != "fast" || deref(d.Error) != "rate limited by gateway" {
		t.Errorf("detail = %+v", d.logEntryJSON)
	}
	checkFallbackPath(t, d)
	f, _ := env.logs.lastSearch()
	if f.ParentRequestID != "r" || f.SortBy != "timestamp" || f.Order != "asc" || f.Limit != 50 || !f.NoContent {
		t.Errorf("path query = %+v", f)
	}

	if code, body := env.do(t, env.client, http.MethodGet, "/api/logs/gone", ""); code != http.StatusNotFound ||
		errCode(t, body) != "not_found" {
		t.Errorf("missing log = %d %s", code, body)
	}
}

func TestGetLogOfChildShowsWholePath(t *testing.T) {
	env := newTestEnv(t)
	addFallbackChain(env)
	d, _ := getLogDetail(t, env, "c1")
	if d.ID != "c1" || d.Attempt != 1 || deref(d.ParentID) != "r" || deref(d.Alias) != "fast" ||
		deref(d.Error) != "payment required" {
		t.Errorf("detail = %+v", d.logEntryJSON)
	}
	checkFallbackPath(t, d)
}

func TestGetLogBodies(t *testing.T) {
	env := newTestEnv(t)
	addFallbackChain(env)
	d, raw := getLogDetail(t, env, "r")
	if string(d.Request["messages"]) != `[{"role":"user","content":"hi"}]` || string(d.Request["params"]) != `{"temperature":0.2}` {
		t.Errorf("request = %s", raw)
	}
	if d.Response != nil {
		t.Errorf("response of a failed attempt = %v", d.Response)
	}
	d, raw = getLogDetail(t, env, "c2")
	if string(d.Response["message"]) != `{"role":"assistant","content":"yo"}` || d.Request != nil {
		t.Errorf("c2 bodies = %s", raw)
	}
	for _, field := range []string{"input_history", "output_message", "params\":{", "error_details", "fallback_index", "virtual_key_id"} {
		if strings.Contains(raw, `"`+field) {
			t.Errorf("detail carries engine field %s: %s", field, raw)
		}
	}
	assertNoEngineWords(t, "detail", raw)
}

func TestLogEntryJoinsRequestCost(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "remora.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ts := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	if err := st.RecordCosts(ctx, []store.RequestCost{{
		LogID: "stored", At: ts, Provider: "up-a", Model: "gpt-x1",
		ActualUSD: new(0.0123), EquivalentUSD: new(0.02),
		ActualState: string(cost.StateExact), EquivalentState: string(cost.StateExact),
	}}); err != nil {
		t.Fatal(err)
	}

	cat := prices.NewCatalog([]store.CatalogEntry{{Source: "openai", Model: "gpt-x1", Input: 2, Output: 8}})
	pricer := cost.New(cost.Deps{Catalog: func() *prices.Catalog { return cat }})

	env := newTestEnv(t)
	env.server.now = func() time.Time { return ts.Add(time.Minute) }
	env.server.d.Costs = NewCosts(st)
	env.server.d.Pricer = pricer

	usage := &bifrost.TokenUsage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}
	env.logs.add(
		bifrost.Log{ID: "stored", Timestamp: ts, Provider: "up-a", Model: "gpt-x1", Status: "success", TokenUsage: usage},
		bifrost.Log{ID: "inline", Timestamp: ts.Add(-time.Second), Provider: "up-a", Model: "gpt-x1", Status: "success", TokenUsage: usage},
		bifrost.Log{ID: "proc", Timestamp: ts.Add(-2 * time.Second), Provider: "up-a", Model: "gpt-x1", Status: "processing"},
	)

	code, body := env.do(t, env.client, http.MethodGet, "/api/logs", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/logs = %d %s", code, body)
	}
	var page gen.LogList
	decode(t, body, &page)
	if len(page.Items) != 3 {
		t.Fatalf("items = %d, want 3", len(page.Items))
	}

	byID := map[string]gen.LogEntry{}
	for _, item := range page.Items {
		byID[item.Id] = item
	}

	// Stored row uses stored request_cost.
	sEntry := byID["stored"]
	if sEntry.ActualCostUsd == nil || math.Abs(*sEntry.ActualCostUsd-0.0123) > 1e-9 ||
		sEntry.EquivalentCostUsd == nil || math.Abs(*sEntry.EquivalentCostUsd-0.02) > 1e-9 ||
		sEntry.SavingUsd == nil || math.Abs(*sEntry.SavingUsd-0.0077) > 1e-9 ||
		sEntry.ActualState == nil || *sEntry.ActualState != gen.CostStateExact ||
		sEntry.EquivalentState == nil || *sEntry.EquivalentState != gen.CostStateExact ||
		sEntry.CostUsd == nil || math.Abs(*sEntry.CostUsd-0.0123) > 1e-9 {
		t.Errorf("stored entry = %+v", sEntry)
	}

	// Missing row priced inline.
	iEntry := byID["inline"]
	if iEntry.ActualCostUsd == nil || math.Abs(*iEntry.ActualCostUsd-0.0028) > 1e-9 ||
		iEntry.EquivalentCostUsd == nil || math.Abs(*iEntry.EquivalentCostUsd-0.0028) > 1e-9 ||
		iEntry.SavingUsd == nil || math.Abs(*iEntry.SavingUsd) > 1e-9 ||
		iEntry.ActualState == nil || *iEntry.ActualState != gen.CostStateEstimated ||
		iEntry.EquivalentState == nil || *iEntry.EquivalentState != gen.CostStateExact ||
		iEntry.CostUsd == nil || math.Abs(*iEntry.CostUsd-0.0028) > 1e-9 {
		t.Errorf("inline entry = %+v", iEntry)
	}

	// Processing row gets null numbers and states.
	pEntry := byID["proc"]
	if pEntry.ActualCostUsd != nil || pEntry.EquivalentCostUsd != nil || pEntry.SavingUsd != nil ||
		pEntry.ActualState != nil || pEntry.EquivalentState != nil || pEntry.CostUsd != nil {
		t.Errorf("processing entry = %+v, want all cost fields nil", pEntry)
	}

	// Detail endpoint carries the same fields.
	code, body = env.do(t, env.client, http.MethodGet, "/api/logs/stored", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/logs/stored = %d %s", code, body)
	}
	var detail gen.LogDetail
	decode(t, body, &detail)
	if detail.ActualCostUsd == nil || math.Abs(*detail.ActualCostUsd-0.0123) > 1e-9 ||
		detail.ActualState == nil || *detail.ActualState != gen.CostStateExact {
		t.Errorf("detail stored = %+v", detail)
	}
}

func TestLogEntryProviderKey(t *testing.T) {
	env := newTestEnv(t)
	env.providers.m = map[string]Provider{
		"up": {
			Name: "up", Kind: "openai-compatible", BaseURL: "http://upstream.test/v1",
			Keys: []ProviderKey{{ID: "key-1", Name: "primary", Value: "s1", Enabled: true}},
		},
	}
	ts := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	env.server.now = func() time.Time { return ts.Add(time.Minute) }
	c401 := 401
	env.logs.add(
		bifrost.Log{
			ID: "known", Timestamp: ts, Provider: "up", Model: "m1", Status: "success", SelectedKeyID: "key-1",
			AttemptTrail: []bifrost.KeyAttempt{
				{KeyID: "key-1", FailureClass: "credential", StatusCode: &c401},
				{KeyID: "gone-id"},
			},
		},
		bifrost.Log{ID: "unknown", Timestamp: ts.Add(-time.Second), Provider: "up", Model: "m1", Status: "success", SelectedKeyID: "gone-id"},
		bifrost.Log{ID: "empty", Timestamp: ts.Add(-2 * time.Second), Provider: "up", Model: "m1", Status: "success"},
	)

	code, body := env.do(t, env.client, http.MethodGet, "/api/logs", "")
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, body)
	}
	var list gen.LogList
	decode(t, body, &list)
	byID := map[string]gen.LogEntry{}
	for _, item := range list.Items {
		byID[item.Id] = item
	}
	if deref(byID["known"].ProviderKey) != "primary" || byID["known"].Attempts != nil {
		t.Errorf("known list entry = %+v, want provider_key primary and nil attempts", byID["known"])
	}
	if deref(byID["unknown"].ProviderKey) != "gone-id" {
		t.Errorf("unknown list entry = %+v, want provider_key gone-id", byID["unknown"])
	}
	if byID["empty"].ProviderKey != nil {
		t.Errorf("empty list entry = %+v, want nil provider_key", byID["empty"])
	}

	code, body = env.do(t, env.client, http.MethodGet, "/api/logs/known", "")
	if code != http.StatusOK {
		t.Fatalf("detail = %d %s", code, body)
	}
	var detail gen.LogDetail
	decode(t, body, &detail)
	if deref(detail.ProviderKey) != "primary" {
		t.Errorf("detail provider_key = %q, want primary", deref(detail.ProviderKey))
	}
	if detail.Attempts == nil || len(*detail.Attempts) != 2 {
		t.Fatalf("detail attempts = %+v, want 2 attempts", detail.Attempts)
	}
	a0, a1 := (*detail.Attempts)[0], (*detail.Attempts)[1]
	if a0.ProviderKey != "primary" || deref(a0.StatusCode) != 401 || deref(a0.Failure) != "credential" {
		t.Errorf("attempt[0] = %+v", a0)
	}
	if a1.ProviderKey != "gone-id" || a1.StatusCode != nil || a1.Failure != nil {
		t.Errorf("attempt[1] = %+v", a1)
	}
}
