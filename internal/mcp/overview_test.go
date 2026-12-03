package mcp

import (
	"net/http"
	"strings"
	"testing"
)

func TestOverview(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /api/health", http.StatusOK, `{"status":"ok","engines":{"router":"ok","accounts":"ok"}}`)
	f.on("GET /api/system/version", http.StatusOK, `{"remora":"1.2.3","engines":[{"name":"x","version":"9"}]}`)
	f.on("GET /api/providers", http.StatusOK, `{"items":[],"total":3}`)
	f.on("GET /api/aliases", http.StatusOK, `{"items":[],"total":5}`)
	f.on("GET /api/keys", http.StatusOK, `{"items":[],"total":2}`)
	f.on("GET /api/accounts", http.StatusOK, `{"items":[],"total":20}`)
	f.on("GET /api/accounts/pool", http.StatusOK, `[{"provider":"codex","enabled":3,"out":[{"id":"a1","reason":"cooling"}]},{"provider":"grok","enabled":1,"out":[]}]`)
	f.on("GET /api/cooling", http.StatusOK, `{"items":[],"total":1}`)
	f.on("GET /api/quota", http.StatusOK, `{"items":[{"provider":"codex","supported":true,"available":2,"cooling":1,"exhausted":0,"sign_in":0,"accounts":[{"account":{}}]}],"total":3}`)
	f.on("GET /api/stats", http.StatusOK, `{"summary":{"actual_cost_usd":0,"equivalent_cost_usd":0,"saving_usd":0,"unpriced":{"actual":0,"equivalent":0}}}`)

	res, out := call(t, f.session(t), "remora_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("isError: %s", text(res))
	}
	for k, want := range map[string]float64{"providers": 3, "aliases": 5, "keys": 2, "accounts": 20, "cooling": 1} {
		if out[k] != want {
			t.Errorf("%s = %v, want %v", k, out[k], want)
		}
	}
	if out["status"] != "ok" || out["version"] != "1.2.3" {
		t.Errorf("status %v version %v", out["status"], out["version"])
	}
	if pool, _ := out["out_of_pool"].([]any); len(pool) != 1 {
		t.Errorf("out_of_pool = %v", out["out_of_pool"])
	}
	quota, _ := out["quota"].([]any)
	if len(quota) != 1 {
		t.Fatalf("quota = %v", out["quota"])
	}
	if q := quota[0].(map[string]any); q["provider"] != "codex" || q["accounts"] != nil {
		t.Errorf("quota[0] = %v, want the header without accounts", q)
	}
	for _, r := range f.requests() {
		if r.Path == "/api/providers" && r.Query != "limit=1" {
			t.Errorf("providers query %q", r.Query)
		}
	}
}

func TestOverviewCost24h(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /api/health", http.StatusOK, `{"status":"ok","engines":{}}`)
	f.on("GET /api/system/version", http.StatusOK, `{"remora":"1.2.3","engines":[]}`)
	f.on("GET /api/providers", http.StatusOK, `{"items":[],"total":1}`)
	f.on("GET /api/aliases", http.StatusOK, `{"items":[],"total":1}`)
	f.on("GET /api/keys", http.StatusOK, `{"items":[],"total":1}`)
	f.on("GET /api/accounts", http.StatusOK, `{"items":[],"total":1}`)
	f.on("GET /api/accounts/pool", http.StatusOK, `[]`)
	f.on("GET /api/cooling", http.StatusOK, `{"items":[],"total":0}`)
	f.on("GET /api/quota", http.StatusOK, `{"items":[],"total":0}`)
	f.on("GET /api/stats", http.StatusOK, `{"summary":{"actual_cost_usd":1.5,"equivalent_cost_usd":4,"saving_usd":2.5,"unpriced":{"actual":1,"equivalent":0}},"series":[],"groups":[]}`)

	cs := f.session(t)
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var desc string
	for _, tool := range tools.Tools {
		if tool.Name == "remora_overview" {
			desc = tool.Description
		}
	}
	if !strings.Contains(desc, "cost") {
		t.Errorf("remora_overview description = %q, want it to name cost", desc)
	}

	res, out := call(t, cs, "remora_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("isError: %s", text(res))
	}
	c24, ok := out["cost_24h"].(map[string]any)
	if !ok {
		t.Fatalf("cost_24h = %T %v, want object", out["cost_24h"], out["cost_24h"])
	}
	if c24["actual_usd"] != 1.5 || c24["equivalent_usd"] != 4.0 || c24["saving_usd"] != 2.5 {
		t.Errorf("cost_24h = %v, want actual 1.5, equivalent 4, saving 2.5", c24)
	}
	unpriced, _ := c24["unpriced"].(map[string]any)
	if unpriced["actual"] != float64(1) || unpriced["equivalent"] != float64(0) {
		t.Errorf("unpriced = %v, want {actual: 1, equivalent: 0}", unpriced)
	}
}
