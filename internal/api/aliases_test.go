package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/costroute"
)

type aliasJSON struct {
	Name          string   `json:"name"`
	Kind          string   `json:"kind"`
	Members       []string `json:"members"`
	Capabilities  []string `json:"capabilities"`
	ContextWindow *int     `json:"context_window"`
	Strategy      *string  `json:"strategy"`
}

type chainJSON struct {
	Targets []struct {
		Provider     string     `json:"provider"`
		Model        string     `json:"model"`
		CoolingUntil *time.Time `json:"cooling_until"`
	} `json:"targets"`
}

func refs(a alias.Alias) []string {
	out := make([]string, 0, len(a.Members))
	for _, m := range a.Members {
		out = append(out, m.Ref)
	}
	return out
}

func TestAliasesCRUD(t *testing.T) {
	env := newTestEnv(t)
	env.aliases.m = map[string]alias.Alias{"cheap": {Name: "cheap", Kind: alias.KindChat, Members: []alias.Member{{Ref: "ag/b"}}}}

	code, body := env.do(t, env.client, http.MethodPost, "/api/aliases",
		`{"name":"fast","kind":"chat","members":["or/a","cheap"],"capabilities":["tools"],"context_window":128000,"strategy":"round-robin"}`)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, body)
	}
	var a aliasJSON
	decode(t, body, &a)
	if a.Name != "fast" || a.Kind != "chat" || !slices.Equal(a.Members, []string{"or/a", "cheap"}) ||
		!slices.Equal(a.Capabilities, []string{"tools"}) || a.ContextWindow == nil || *a.ContextWindow != 128000 ||
		a.Strategy == nil || *a.Strategy != "round-robin" {
		t.Errorf("create = %s", body)
	}

	code, body = env.do(t, env.client, http.MethodGet, "/api/aliases/fast", "")
	if code != http.StatusOK {
		t.Fatalf("get = %d %s", code, body)
	}
	decode(t, body, &a)
	if !slices.Equal(a.Members, []string{"or/a", "cheap"}) {
		t.Errorf("get = %s", body)
	}

	code, body = env.do(t, env.client, http.MethodPut, "/api/aliases/fast", `{"name":"fast","kind":"chat","members":["cheap","or/a"]}`)
	if code != http.StatusOK {
		t.Fatalf("put = %d %s", code, body)
	}
	if !strings.Contains(string(body), `"capabilities":[]`) {
		t.Errorf("put answer has no empty capabilities list: %s", body)
	}
	stored, _ := env.aliases.Get(t.Context(), "fast")
	if got := refs(stored); !slices.Equal(got, []string{"cheap", "or/a"}) || stored.Strategy != alias.StrategyPriority {
		t.Errorf("stored after PUT = %+v", stored)
	}
	if !strings.Contains(string(body), `"strategy":"priority"`) {
		t.Errorf("put answer does not name the default strategy: %s", body)
	}
	if code, body := env.do(t, env.client, http.MethodPut, "/api/aliases/fast", `{"name":"slow","kind":"chat","members":["or/a"]}`); code != http.StatusBadRequest {
		t.Errorf("put with a different name = %d %s", code, body)
	}
	if code, body := env.do(t, env.client, http.MethodPost, "/api/aliases", `{"name":"fast","kind":"chat","members":["or/a"]}`); code != http.StatusConflict {
		t.Errorf("create duplicate = %d %s", code, body)
	}

	if code, body := env.do(t, env.client, http.MethodDelete, "/api/aliases/fast", ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", code, body)
	}
	if code, body := env.do(t, env.client, http.MethodGet, "/api/aliases/fast", ""); code != http.StatusNotFound {
		t.Errorf("get after delete = %d %s", code, body)
	}
	if code, body := env.do(t, env.client, http.MethodDelete, "/api/aliases/fast", ""); code != http.StatusNotFound {
		t.Errorf("delete again = %d %s", code, body)
	}
}

func TestAliasErrors(t *testing.T) {
	env := newTestEnv(t)
	for _, tc := range []struct {
		name, body string
		putErr     error
		contains   string
	}{
		{"cycle", `{"name":"a","kind":"chat","members":["b"]}`, fmt.Errorf("reconcile: change: %w", fmt.Errorf("%w: a -> b -> a", alias.ErrCycle)), "cycle"},
		{"unknown member", `{"name":"a","kind":"chat","members":["nope"]}`, fmt.Errorf("%w: %q in a", alias.ErrUnknownMember, "nope"), "unknown member"},
		{"unknown kind", `{"name":"a","kind":"images","members":["or/a"]}`, nil, "kind"},
		{"no members", `{"name":"a","kind":"chat","members":[]}`, nil, "member"},
		{"empty member", `{"name":"a","kind":"chat","members":[""]}`, nil, "member"},
		{"bad name", `{"name":" a","kind":"chat","members":["or/a"]}`, nil, "name"},
		{"negative context window", `{"name":"a","kind":"chat","members":["or/a"],"context_window":-1}`, nil, "context_window"},
		{"unknown strategy", `{"name":"a","kind":"chat","members":["or/a"],"strategy":"fallback"}`, nil, `strategy must be one of priority, fill-first, round-robin, random, p2c, least-used, cost; got \"fallback\"`},
		{"thinking on an api-key member", `{"name":"a","kind":"chat","members":["up-a/m1(low)"]}`, nil, "applies only to subscription models"},
		{"unknown thinking level", `{"name":"a","kind":"chat","members":["antigravity/gemini-3-flash(extreme)"]}`, nil, `got \"extreme\"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env.aliases.mu.Lock()
			env.aliases.putErr = tc.putErr
			env.aliases.mu.Unlock()
			code, body := env.do(t, env.client, http.MethodPost, "/api/aliases", tc.body)
			if code != http.StatusBadRequest || errCode(t, body) != "invalid_request" {
				t.Errorf("status = %d %s, want 400 invalid_request", code, body)
			}
			if !strings.Contains(string(body), tc.contains) {
				t.Errorf("body %s does not mention %q", body, tc.contains)
			}
		})
	}
}

func TestAliasChain(t *testing.T) {
	env := newTestEnv(t)
	env.aliases.m = map[string]alias.Alias{
		"fast": {Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "or/a"}, {Ref: "ag/b"}}},
	}
	until := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	env.aliases.setCooling(Cooling{Target: alias.Target{Provider: "ag", Model: "b"}, Until: until, Reason: "rate limited"})

	code, body := env.do(t, env.client, http.MethodGet, "/api/aliases/fast/chain", "")
	if code != http.StatusOK {
		t.Fatalf("chain = %d %s", code, body)
	}
	var c chainJSON
	decode(t, body, &c)
	if len(c.Targets) != 2 || c.Targets[0].Provider != "or" || c.Targets[0].Model != "a" || c.Targets[1].Provider != "ag" || c.Targets[1].Model != "b" {
		t.Fatalf("chain = %s", body)
	}
	if c.Targets[0].CoolingUntil != nil {
		t.Errorf("targets[0] cooling = %v, want none", c.Targets[0].CoolingUntil)
	}
	if c.Targets[1].CoolingUntil == nil || !c.Targets[1].CoolingUntil.Equal(until) {
		t.Errorf("targets[1] cooling = %v, want %v", c.Targets[1].CoolingUntil, until)
	}
	if code, body := env.do(t, env.client, http.MethodGet, "/api/aliases/none/chain", ""); code != http.StatusNotFound {
		t.Errorf("chain of unknown alias = %d %s", code, body)
	}
}

func TestCompileAlias(t *testing.T) {
	env := newTestEnv(t)
	env.aliases.m = map[string]alias.Alias{
		"fast": {Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "or/a"}, {Ref: "ag/b"}}},
	}
	code, body := env.do(t, env.client, http.MethodPost, "/api/aliases/compile", `{"name":"draft","kind":"chat","members":["fast","or/c"]}`)
	if code != http.StatusOK {
		t.Fatalf("compile = %d %s", code, body)
	}
	var c chainJSON
	decode(t, body, &c)
	var got []string
	for _, tg := range c.Targets {
		got = append(got, tg.Provider+"/"+tg.Model)
	}
	if !slices.Equal(got, []string{"or/a", "ag/b", "or/c"}) {
		t.Errorf("compiled = %v", got)
	}
	if _, err := env.aliases.Get(t.Context(), "draft"); err == nil {
		t.Error("compile stored the alias")
	}

	// fast -> draft -> fast: a cycle through the stored alias.
	env.aliases.m["fast"] = alias.Alias{Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "draft"}}}
	code, body = env.do(t, env.client, http.MethodPost, "/api/aliases/compile", `{"name":"draft","kind":"chat","members":["fast"]}`)
	if code != http.StatusBadRequest || errCode(t, body) != "invalid_request" || !strings.Contains(string(body), "cycle") {
		t.Errorf("compile cycle = %d %s", code, body)
	}
}

func TestListCooling(t *testing.T) {
	env := newTestEnv(t)
	env.aliases.m = map[string]alias.Alias{
		"fast":  {Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "or/a"}, {Ref: "ag/b"}}},
		"smart": {Name: "smart", Kind: alias.KindChat, Members: []alias.Member{{Ref: "ag/b"}}},
		"other": {Name: "other", Kind: alias.KindChat, Members: []alias.Member{{Ref: "or/a"}}},
	}
	until := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	env.aliases.setCooling(Cooling{Target: alias.Target{Provider: "ag", Model: "b"}, Until: until, Reason: "rate limited"})

	code, body := env.do(t, env.client, http.MethodGet, "/api/cooling", "")
	if code != http.StatusOK {
		t.Fatalf("cooling = %d %s", code, body)
	}
	var list struct {
		Items []struct {
			Provider, Model, Reason string
			Until                   time.Time
			Aliases                 []string
		}
		Total int
	}
	decode(t, body, &list)
	if list.Total != 1 || len(list.Items) != 1 {
		t.Fatalf("cooling = %s", body)
	}
	it := list.Items[0]
	if it.Provider != "ag" || it.Model != "b" || it.Reason != "rate limited" || !it.Until.Equal(until) ||
		!slices.Equal(it.Aliases, []string{"fast", "smart"}) {
		t.Errorf("cooling item = %+v", it)
	}

	// A slow member leaves only the aliases with that attempt timeout.
	smart := env.aliases.m["smart"]
	smart.AttemptTimeoutSeconds = 30
	env.aliases.m["smart"] = smart
	fast := env.aliases.m["fast"]
	fast.AttemptTimeoutSeconds = 90
	env.aliases.m["fast"] = fast
	env.aliases.setCooling(Cooling{Target: alias.Target{Provider: "ag", Model: "b"}, Until: until, Reason: "slow at 30s"})
	_, body = env.do(t, env.client, http.MethodGet, "/api/cooling", "")
	decode(t, body, &list)
	if list.Total != 1 || !slices.Equal(list.Items[0].Aliases, []string{"smart"}) {
		t.Errorf("slow member = %s, want it listed for smart only", body)
	}
	for name, want := range map[string]bool{"smart": true, "fast": false} {
		_, body = env.do(t, env.client, http.MethodGet, "/api/aliases/"+name+"/chain", "")
		if got := strings.Contains(string(body), "cooling_until"); got != want {
			t.Errorf("%s chain = %s, want cooling %v", name, body, want)
		}
	}

	code, body = env.do(t, env.client, http.MethodGet, "/api/cooling?q=nothing", "")
	if code != http.StatusOK || strings.TrimSpace(string(body)) != `{"items":[],"total":0}` {
		t.Errorf("cooling ?q=nothing = %d %s", code, body)
	}
}

func TestListAliasesFilter(t *testing.T) {
	env := newTestEnv(t)
	env.aliases.m = map[string]alias.Alias{
		"fast":  {Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "or/a"}}},
		"smart": {Name: "smart", Kind: alias.KindChat, Members: []alias.Member{{Ref: "or/b"}}},
		"embed": {Name: "embed", Kind: alias.KindEmbeddings, Members: []alias.Member{{Ref: "or/e"}}},
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"", []string{"embed", "fast", "smart"}},
		{"?kind=embeddings", []string{"embed"}},
		{"?q=SMA", []string{"smart"}},
		{"?kind=chat&q=fa", []string{"fast"}},
		{"?limit=1&offset=2", []string{"smart"}},
	} {
		code, body := env.do(t, env.client, http.MethodGet, "/api/aliases"+tc.query, "")
		if code != http.StatusOK {
			t.Fatalf("list %s = %d %s", tc.query, code, body)
		}
		var list struct {
			Items []aliasJSON
			Total int
		}
		decode(t, body, &list)
		var names []string
		for _, a := range list.Items {
			names = append(names, a.Name)
		}
		if !slices.Equal(names, tc.want) {
			t.Errorf("list %s = %v, want %v", tc.query, names, tc.want)
		}
	}
	if code, body := env.do(t, env.client, http.MethodGet, "/api/aliases?kind=images", ""); code != http.StatusBadRequest {
		t.Errorf("list with an unknown kind = %d %s", code, body)
	}
}

func TestFromGenAliasThinkingSuffix(t *testing.T) {
	env := newTestEnv(t)
	code, body := env.do(t, env.client, http.MethodPost, "/api/aliases",
		`{"name":"flash-fast","kind":"chat","members":["antigravity/gemini-3-flash(low)"]}`)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("status = %d %s", code, body)
	}
	env.aliases.mu.Lock()
	got := env.aliases.m["flash-fast"].Members
	env.aliases.mu.Unlock()
	if len(got) != 1 || got[0].Ref != "antigravity/gemini-3-flash(low)" {
		t.Fatalf("stored members %+v, want the ref unchanged", got)
	}
}

func TestFromGenAliasStrategy(t *testing.T) {
	env := newTestEnv(t)
	check := func(body, want string) {
		t.Helper()
		code, out := env.do(t, env.client, http.MethodPost, "/api/aliases/compile", body)
		if code != http.StatusOK {
			t.Fatalf("compile %s = %d %s", body, code, out)
		}
		code, out = env.do(t, env.client, http.MethodPost, "/api/aliases", body)
		if code != http.StatusCreated {
			t.Fatalf("create %s = %d %s", body, code, out)
		}
		var a aliasJSON
		decode(t, out, &a)
		if a.Strategy == nil || *a.Strategy != want {
			t.Errorf("create %s answered strategy %v, want %q", body, a.Strategy, want)
		}
		env.aliases.mu.Lock()
		got := env.aliases.m[a.Name].Strategy
		env.aliases.mu.Unlock()
		if string(got) != want {
			t.Errorf("stored strategy %q, want %q", got, want)
		}
	}
	check(`{"name":"none","kind":"chat","members":["or/a"]}`, "priority")
	for _, st := range alias.Strategies {
		check(fmt.Sprintf(`{"name":"s-%s","kind":"chat","members":["or/a"],"strategy":%q}`, st, st), string(st))
	}
}

func TestCompileAliasMarket(t *testing.T) {
	env := newTestEnv(t)
	env.providers.m = map[string]Provider{
		"sp":   {Name: "sp", Kind: "surplus"},
		"up-a": {Name: "up-a", Kind: "openai-compatible", BaseURL: "http://up-a.test/v1"},
	}
	in := int64(900)
	out := int64(1800)
	env.surplus.setMarket(map[string]surplusQuote{
		"m": {Input: &in, Output: &out, HealthySellers: 2},
	}, time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), "")

	code, body := env.do(t, env.client, http.MethodPost, "/api/aliases/compile", `{"name":"draft","kind":"chat","members":["sp/m","up-a/m"]}`)
	if code != http.StatusOK {
		t.Fatalf("compile = %d %s", code, body)
	}
	var resp struct {
		Targets []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
			Market   *struct {
				Model          string   `json:"model"`
				Input          *float64 `json:"input"`
				Output         *float64 `json:"output"`
				HealthySellers int      `json:"healthy_sellers"`
			} `json:"market"`
		} `json:"targets"`
	}
	decode(t, body, &resp)
	if len(resp.Targets) != 2 {
		t.Fatalf("targets = %s", body)
	}
	if resp.Targets[0].Market == nil || resp.Targets[0].Market.Model != "m" ||
		resp.Targets[0].Market.Input == nil || *resp.Targets[0].Market.Input != 0.0009 ||
		resp.Targets[0].Market.HealthySellers != 2 {
		t.Errorf("targets[0].market = %+v", resp.Targets[0].Market)
	}
	if resp.Targets[1].Market != nil {
		t.Errorf("targets[1].market = %+v, want nil", resp.Targets[1].Market)
	}
}

func TestFromGenAliasCost(t *testing.T) {
	env := newTestEnv(t)

	// cost without cost_mix is accepted.
	code, body := env.do(t, env.client, http.MethodPost, "/api/aliases",
		`{"name":"cheap","kind":"chat","members":["or/a"],"strategy":"cost"}`)
	if code != http.StatusCreated {
		t.Fatalf("create cost = %d %s", code, body)
	}
	if !strings.Contains(string(body), `"strategy":"cost"`) || strings.Contains(string(body), `"cost_mix"`) {
		t.Errorf("create cost body = %s", body)
	}

	// cost with cost_mix round-trips through API and store.
	code, body = env.do(t, env.client, http.MethodPut, "/api/aliases/cheap",
		`{"name":"cheap","kind":"chat","members":["or/a"],"strategy":"cost","cost_mix":{"in":0.7,"out":0.1,"cache":0.2}}`)
	if code != http.StatusOK {
		t.Fatalf("put cost with mix = %d %s", code, body)
	}
	var got struct {
		Strategy string `json:"strategy"`
		CostMix  *struct {
			In    float64 `json:"in"`
			Out   float64 `json:"out"`
			Cache float64 `json:"cache"`
		} `json:"cost_mix"`
	}
	decode(t, body, &got)
	if got.Strategy != "cost" || got.CostMix == nil || got.CostMix.In != 0.7 || got.CostMix.Out != 0.1 || got.CostMix.Cache != 0.2 {
		t.Errorf("put cost with mix = %s", body)
	}
	stored, _ := env.aliases.Get(t.Context(), "cheap")
	if stored.Strategy != alias.StrategyCost || stored.CostMix == nil || *stored.CostMix != (alias.CostMix{In: 0.7, Out: 0.1, Cache: 0.2}) {
		t.Errorf("stored = %+v", stored)
	}

	// PUT with cost_mix: null clears it.
	code, body = env.do(t, env.client, http.MethodPut, "/api/aliases/cheap",
		`{"name":"cheap","kind":"chat","members":["or/a"],"strategy":"cost","cost_mix":null}`)
	if code != http.StatusOK {
		t.Fatalf("put cost null mix = %d %s", code, body)
	}
	stored, _ = env.aliases.Get(t.Context(), "cheap")
	if stored.CostMix != nil {
		t.Errorf("stored CostMix after null = %+v, want nil", stored.CostMix)
	}

	for _, tc := range []struct {
		name, body, want string
	}{
		{
			"cost_mix with random",
			`{"name":"bad1","kind":"chat","members":["or/a"],"strategy":"random","cost_mix":{"in":0.7,"out":0.1,"cache":0.2}}`,
			"cost_mix applies only to strategy cost",
		},
		{
			"cost_mix with default priority",
			`{"name":"bad2","kind":"chat","members":["or/a"],"cost_mix":{"in":1,"out":0,"cache":0}}`,
			"cost_mix applies only to strategy cost",
		},
		{
			"zero sum",
			`{"name":"bad3","kind":"chat","members":["or/a"],"strategy":"cost","cost_mix":{"in":0,"out":0,"cache":0}}`,
			"cost_mix: shares must be ≥ 0 and add up to more than 0",
		},
		{
			"negative share",
			`{"name":"bad4","kind":"chat","members":["or/a"],"strategy":"cost","cost_mix":{"in":-1,"out":1,"cache":0}}`,
			"cost_mix: shares must be ≥ 0 and add up to more than 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := env.do(t, env.client, http.MethodPost, "/api/aliases", tc.body)
			if code != http.StatusBadRequest || !strings.Contains(string(body), tc.want) {
				t.Errorf("post = %d %s, want 400 containing %q", code, body, tc.want)
			}
		})
	}
}

func TestGetAliasChainCostView(t *testing.T) {
	env := newTestEnv(t)
	env.aliases.m = map[string]alias.Alias{
		"cheap": {
			Name:     "cheap",
			Kind:     alias.KindChat,
			Strategy: alias.StrategyCost,
			Members:  []alias.Member{{Ref: "sp/dear"}, {Ref: "sp/best"}, {Ref: "up-a/m1"}, {Ref: "sp/cool"}},
		},
	}
	until := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	env.aliases.setCooling(Cooling{Target: alias.Target{Provider: "sp", Model: "cool"}, Until: until, Reason: "429"})

	usdBest := 0.175
	discBest := 50.0
	trendBest := "down"
	hsBest := 3
	usdDear := 0.525
	hsDear := 2

	var gotAlias alias.Alias
	var gotRefs []string
	var gotCooling map[alias.Target]time.Time
	env.costRanker.explainFn = func(a alias.Alias, refs []string, cooling map[alias.Target]time.Time) costroute.View {
		gotAlias = a
		gotRefs = slices.Clone(refs)
		gotCooling = cooling
		return costroute.View{
			Mix:       alias.CostMix{In: 0.75, Out: 0.25, Cache: 0},
			MixSource: "default",
			Pick:      "sp/best",
			Reason:    "Cheapest live member at this alias's token mix.",
			Members: []costroute.MemberView{
				{Ref: "sp/best", State: "priced", EffectiveUSD: &usdBest, DiscountPct: &discBest, Trend: &trendBest, HealthySellers: &hsBest},
				{Ref: "sp/dear", State: "priced", EffectiveUSD: &usdDear, HealthySellers: &hsDear},
				{Ref: "up-a/m1", State: "unpriced"},
				{Ref: "sp/cool", State: "cooling"},
			},
		}
	}

	code, body := env.do(t, env.client, http.MethodGet, "/api/aliases/cheap/chain", "")
	if code != http.StatusOK {
		t.Fatalf("chain = %d %s", code, body)
	}
	if gotAlias.Name != "cheap" || gotAlias.Strategy != alias.StrategyCost {
		t.Errorf("Explain got alias %+v", gotAlias)
	}
	if !slices.Equal(gotRefs, []string{"sp/dear", "sp/best", "up-a/m1", "sp/cool"}) {
		t.Errorf("Explain got refs = %v", gotRefs)
	}
	if _, ok := gotCooling[alias.Target{Provider: "sp", Model: "cool"}]; !ok {
		t.Errorf("Explain got cooling = %v, missing sp/cool", gotCooling)
	}

	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	costObj, ok := raw["cost"].(map[string]any)
	if !ok {
		t.Fatalf("missing cost object in %s", body)
	}
	if costObj["pick"] != "sp/best" || costObj["reason"] != "Cheapest live member at this alias's token mix." || costObj["mix_source"] != "default" {
		t.Errorf("cost summary = %v", costObj)
	}
	members, ok := costObj["members"].([]any)
	if !ok || len(members) != 4 {
		t.Fatalf("cost.members = %v", costObj["members"])
	}
	m0 := members[0].(map[string]any)
	if m0["ref"] != "sp/best" || m0["state"] != "priced" || m0["effective_usd_per_mtok"] != 0.175 ||
		m0["discount_pct"] != 50.0 || m0["trend"] != "down" || m0["healthy_sellers"] != float64(3) {
		t.Errorf("members[0] = %v", m0)
	}
	m1 := members[1].(map[string]any)
	if m1["ref"] != "sp/dear" || m1["effective_usd_per_mtok"] != 0.525 {
		t.Errorf("members[1] = %v", m1)
	}
	if _, exists := m1["discount_pct"]; exists {
		t.Errorf("members[1] unexpectedly has discount_pct: %v", m1)
	}
	if _, exists := m1["trend"]; exists {
		t.Errorf("members[1] unexpectedly has trend: %v", m1)
	}
	m2 := members[2].(map[string]any)
	if m2["ref"] != "up-a/m1" || m2["state"] != "unpriced" {
		t.Errorf("members[2] = %v", m2)
	}
	for _, key := range []string{"effective_usd_per_mtok", "discount_pct", "trend", "healthy_sellers"} {
		if _, exists := m2[key]; exists {
			t.Errorf("unpriced member unexpectedly has key %q: %v", key, m2)
		}
	}
	m3 := members[3].(map[string]any)
	if m3["ref"] != "sp/cool" || m3["state"] != "cooling" {
		t.Errorf("members[3] = %v", m3)
	}
}

func TestGetAliasChainNoCostViewForPriority(t *testing.T) {
	env := newTestEnv(t)
	env.aliases.m = map[string]alias.Alias{
		"fast": {Name: "fast", Kind: alias.KindChat, Strategy: alias.StrategyPriority, Members: []alias.Member{{Ref: "or/a"}, {Ref: "ag/b"}}},
	}
	called := false
	env.costRanker.explainFn = func(alias.Alias, []string, map[alias.Target]time.Time) costroute.View {
		called = true
		return costroute.View{}
	}

	code, body := env.do(t, env.client, http.MethodGet, "/api/aliases/fast/chain", "")
	if code != http.StatusOK {
		t.Fatalf("chain = %d %s", code, body)
	}
	if called {
		t.Fatal("Explain should not be called for priority alias")
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if _, exists := raw["cost"]; exists {
		t.Fatalf("priority alias unexpectedly returned cost key: %s", body)
	}
}

func TestCompileAliasCostView(t *testing.T) {
	env := newTestEnv(t)
	env.costRanker.ranker = costroute.New(nil, nil, nil)

	code, body := env.do(t, env.client, http.MethodPost, "/api/aliases/compile",
		`{"name":"draft-cost","kind":"chat","strategy":"cost","cost_mix":{"in":0.7,"out":0.1,"cache":0.2},"members":["sp/a","up-a/b"]}`)
	if code != http.StatusOK {
		t.Fatalf("compile = %d %s", code, body)
	}
	var raw struct {
		Targets []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"targets"`
		Cost *struct {
			Mix struct {
				In    float64 `json:"in"`
				Out   float64 `json:"out"`
				Cache float64 `json:"cache"`
			} `json:"mix"`
			MixSource string `json:"mix_source"`
			Pick      string `json:"pick"`
			Reason    string `json:"reason"`
			Members   []struct {
				Ref   string `json:"ref"`
				State string `json:"state"`
			} `json:"members"`
		} `json:"cost"`
	}
	decode(t, body, &raw)
	if len(raw.Targets) != 2 {
		t.Fatalf("targets = %v", raw.Targets)
	}
	if raw.Cost == nil {
		t.Fatalf("expected cost view in %s", body)
	}
	if raw.Cost.MixSource != "pinned" {
		t.Errorf("mix_source = %q, want pinned", raw.Cost.MixSource)
	}
	if raw.Cost.Mix.In != 0.7 || raw.Cost.Mix.Out != 0.1 || raw.Cost.Mix.Cache != 0.2 {
		t.Errorf("mix = %+v, want {0.7 0.1 0.2}", raw.Cost.Mix)
	}
	if raw.Cost.Pick != "sp/a" || raw.Cost.Reason == "" || len(raw.Cost.Members) != 2 {
		t.Errorf("cost = %+v", raw.Cost)
	}
}

func TestCostAliasViewFiltersUnavailableSubscriptionMembers(t *testing.T) {
	env := newTestEnv(t)
	env.server.d.Available = func(targets []alias.Target) ([]alias.Target, []string) {
		var kept []alias.Target
		var skipped []string
		for _, tgt := range targets {
			if tgt.Provider == "codex" {
				skipped = append(skipped, tgt.Provider)
				continue
			}
			kept = append(kept, tgt)
		}
		return kept, skipped
	}
	env.costRanker.ranker = costroute.New(nil, nil, nil)
	if code, body := env.do(t, env.client, http.MethodPost, "/api/aliases",
		`{"name":"cheap","kind":"chat","strategy":"cost","members":["codex/gpt-5","up-a/m1"]}`); code != http.StatusCreated {
		t.Fatalf("create alias = %d %s", code, body)
	}

	var got struct {
		Cost *struct {
			Pick string `json:"pick"`
		} `json:"cost"`
	}
	code, body := env.do(t, env.client, http.MethodGet, "/api/aliases/cheap/chain", "")
	if code != http.StatusOK {
		t.Fatalf("GET chain status %d: %s", code, body)
	}
	decode(t, body, &got)
	if got.Cost == nil || got.Cost.Pick != "up-a/m1" {
		t.Fatalf("GET chain cost = %+v, want pick up-a/m1", got.Cost)
	}

	got.Cost = nil
	code, body = env.do(t, env.client, http.MethodPost, "/api/aliases/compile",
		`{"name":"cheap","kind":"chat","strategy":"cost","members":["codex/gpt-5","up-a/m1"]}`)
	if code != http.StatusOK {
		t.Fatalf("POST compile status %d: %s", code, body)
	}
	decode(t, body, &got)
	if got.Cost == nil || got.Cost.Pick != "up-a/m1" {
		t.Fatalf("POST compile cost = %+v, want pick up-a/m1", got.Cost)
	}
}

func TestAliasAttemptTimeout(t *testing.T) {
	env := newTestEnv(t)
	put := func(kind string, seconds int) (int, []byte) {
		return env.do(t, env.client, http.MethodPost, "/api/aliases/compile",
			fmt.Sprintf(`{"name":"x","kind":%q,"members":["or/a"],"capabilities":[],"attempt_timeout_seconds":%d}`, kind, seconds))
	}
	for _, tc := range []struct {
		kind    string
		seconds int
		ok      bool
	}{{"chat", 30, true}, {"chat", 300, true}, {"chat", 0, true}, {"chat", 301, false}, {"chat", -1, false}, {"transcription", 30, false}} {
		code, body := put(tc.kind, tc.seconds)
		if (code == http.StatusOK) != tc.ok || !tc.ok && !strings.Contains(string(body), "attempt_timeout_seconds") {
			t.Errorf("%s %d = %d %s, want ok %v", tc.kind, tc.seconds, code, body, tc.ok)
		}
	}
	if a := toGenAlias(alias.Alias{AttemptTimeoutSeconds: 30}); a.AttemptTimeoutSeconds == nil || *a.AttemptTimeoutSeconds != 30 {
		t.Errorf("answer = %+v, want 30 s", a)
	}
}
