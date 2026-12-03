package api

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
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
