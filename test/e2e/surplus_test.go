//go:build e2e

package e2e

import (
	"bytes"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	fakesurplus "github.com/47vigen/remora/test/fakes/surplus"
)

type coolingItem struct {
	Provider string    `json:"provider"`
	Model    string    `json:"model"`
	Until    time.Time `json:"until"`
	Reason   string    `json:"reason"`
}

type providerMarketResponse struct {
	FetchedAt *time.Time `json:"fetched_at"`
	Error     *string    `json:"error"`
	Models    []struct {
		Model          string   `json:"model"`
		Input          *float64 `json:"input"`
		Output         *float64 `json:"output"`
		DirectInput    *float64 `json:"direct_input"`
		DirectOutput   *float64 `json:"direct_output"`
		HealthySellers int      `json:"healthy_sellers"`
		DiscountPct    *float64 `json:"discount_pct"`
	} `json:"models"`
}

type quotaBalancesResponse struct {
	Balances []struct {
		Provider  string    `json:"provider"`
		CreditUSD float64   `json:"credit_usd"`
		CheckedAt time.Time `json:"checked_at"`
		Error     *string   `json:"error"`
	} `json:"balances"`
}

func postSurplusScript(t *testing.T, name string, s fakesurplus.Script) {
	t.Helper()
	code, body := do(t, http.MethodPost, fakesURL(t, "/_control/surplus/"+name), mustJSON(t, s))
	if code != http.StatusNoContent && code != http.StatusOK {
		t.Fatalf("POST /_control/surplus/%s = %d: %s", name, code, body)
	}
}

func surplusPaths(t *testing.T, name string) []string {
	t.Helper()
	code, body := get(t, fakesURL(t, "/_control/surplus/"+name+"/paths"))
	if code != http.StatusOK {
		t.Fatalf("GET /_control/surplus/%s/paths = %d: %s", name, code, body)
	}
	var paths []string
	decodeJSON(t, body, &paths)
	return paths
}

func surplusRequests(t *testing.T, name string) []string {
	t.Helper()
	code, body := get(t, fakesURL(t, "/_control/surplus/"+name+"/requests"))
	if code != http.StatusOK {
		t.Fatalf("GET /_control/surplus/%s/requests = %d: %s", name, code, body)
	}
	var ids []string
	decodeJSON(t, body, &ids)
	return ids
}

func getCostLogByID(t *testing.T, a *admin, id string) costLogEntry {
	t.Helper()
	raw := a.must(http.MethodGet, "/api/logs/"+url.PathEscape(id), "", http.StatusOK)
	var entry costLogEntry
	decodeJSON(t, raw, &entry)
	return entry
}

func coolingList(t *testing.T, a *admin) []coolingItem {
	t.Helper()
	raw := a.must(http.MethodGet, "/api/cooling?limit=200", "", http.StatusOK)
	var page struct {
		Items []coolingItem `json:"items"`
	}
	decodeJSON(t, raw, &page)
	return page.Items
}

func hasCooling(items []coolingItem, provider, model string) bool {
	for _, it := range items {
		if it.Provider == provider && it.Model == model {
			return true
		}
	}
	return false
}

func awaitNoSurplusCooling(t *testing.T, a *admin) {
	t.Helper()
	eventually(t, 75*time.Second, "no surplus provider in /api/cooling", func() bool {
		for _, it := range coolingList(t, a) {
			if it.Provider == "sp" || it.Provider == "sp-plain" {
				return false
			}
		}
		return true
	})
}

func awaitSurplusReady(t *testing.T, a *admin) {
	t.Helper()
	eventually(t, 20*time.Second, "surplus market, models, and balances populated", func() bool {
		var mkt providerMarketResponse
		decodeJSON(t, a.must(http.MethodGet, "/api/providers/sp/market", "", http.StatusOK), &mkt)
		if mkt.FetchedAt == nil || len(mkt.Models) == 0 {
			return false
		}
		var mods struct {
			Models []string `json:"models"`
		}
		decodeJSON(t, a.must(http.MethodGet, "/api/providers/sp/models", "", http.StatusOK), &mods)
		if len(mods.Models) == 0 {
			return false
		}
		var q quotaBalancesResponse
		decodeJSON(t, a.must(http.MethodGet, "/api/quota", "", http.StatusOK), &q)
		var seenSP, seenPlain bool
		for _, b := range q.Balances {
			switch b.Provider {
			case "sp":
				seenSP = true
			case "sp-plain":
				seenPlain = true
			}
		}
		return seenSP && seenPlain
	})
}

func TestSurplusFloorPaths(t *testing.T) {
	a := loginClient(t)
	awaitSurplusReady(t, a)
	resetFakes(t)

	wantStatus(t, chat(t, chatBody("sp/m1", false)), http.StatusOK)
	wantStatus(t, doV1(t, http.MethodPost, "/v1/embeddings", keyFull, map[string]any{
		"model": "sp/m1",
		"input": "hello",
	}), http.StatusOK)
	wantStatus(t, chat(t, chatBody("sp-plain/m1", false)), http.StatusOK)

	var testResp struct {
		OK bool `json:"ok"`
	}
	decodeJSON(t, a.must(http.MethodPost, "/api/providers/sp/test", "", http.StatusOK), &testResp)
	if !testResp.OK {
		t.Fatal("POST /api/providers/sp/test ok = false, want true")
	}

	paths := surplusPaths(t, "a")
	for _, want := range []string{"/min30/v1/chat/completions", "/v1/embeddings", "/v1/chat/completions", "/v1/models"} {
		if !slices.Contains(paths, want) {
			t.Errorf("paths = %v, want %q", paths, want)
		}
	}
	for _, unwanted := range []string{"/min30/v1/embeddings", "/min30/v1/models"} {
		if slices.Contains(paths, unwanted) {
			t.Errorf("paths = %v, must not contain %q", paths, unwanted)
		}
	}
}

func TestSurplusInlineCharge(t *testing.T) {
	a := loginClient(t)
	awaitSurplusReady(t, a)
	resetFakes(t)

	charge := int64(1500)
	postSurplusScript(t, "a", fakesurplus.Script{Charge: &charge, ChargeIn: fakesurplus.ChargeInline})
	before, _ := existingCostLogIDs(t, a, "sp")

	wantStatus(t, chat(t, chatBody("sp/m1", false)), http.StatusOK)

	row := awaitNewCostLog(t, a, "sp", before)
	var detail costLogEntry
	eventually(t, 10*time.Second, "GET /api/logs/{id} exact inline cost", func() bool {
		detail = getCostLogByID(t, a, row.ID)
		return detail.ActualState != nil && *detail.ActualState == "exact" && detail.EquivalentState != nil
	})
	wantCostNear(t, "actual_cost_usd", detail.ActualCostUSD, 0.0015)
	wantState(t, "actual_state", detail.ActualState, "exact")
	// Fake m1 usage is 3 prompt + 5 completion tokens; direct rates are $3/1M input and $15/1M output.
	wantEquiv := (3.0*3 + 5.0*15) / 1e6
	wantCostNear(t, "equivalent_cost_usd", detail.EquivalentCostUSD, wantEquiv)
	wantState(t, "equivalent_state", detail.EquivalentState, "exact")
}

func TestSurplusStreamChargeByLookup(t *testing.T) {
	a := loginClient(t)
	awaitSurplusReady(t, a)
	resetFakes(t)

	charge := int64(2100)
	postSurplusScript(t, "a", fakesurplus.Script{Charge: &charge, ChargeIn: fakesurplus.ChargeRequests})
	before, _ := existingCostLogIDs(t, a, "sp")

	rep := chat(t, chatBody("sp/m1", true))
	wantStatus(t, rep, http.StatusOK)
	var text strings.Builder
	for _, c := range streamChunks(t, rep) {
		for _, ch := range c.Choices {
			text.WriteString(ch.Delta.Content)
		}
	}
	if !bytes.Equal([]byte(text.String()), []byte(persian)) {
		t.Fatalf("streamed text = %q (%x), want %q (%x)", text.String(), []byte(text.String()), persian, []byte(persian))
	}

	row := awaitNewCostLog(t, a, "sp", before)
	var detail costLogEntry
	eventually(t, 15*time.Second, "stream charge settled via /v1/requests", func() bool {
		detail = getCostLogByID(t, a, row.ID)
		return detail.ActualState != nil && *detail.ActualState == "exact"
	})
	wantCostNear(t, "actual_cost_usd", detail.ActualCostUSD, 0.0021)
	if reqs := surplusRequests(t, "a"); len(reqs) != 1 {
		t.Errorf("/v1/requests lookups = %v, want 1", reqs)
	}
}

func TestSurplusNonStreamChargeByLookup(t *testing.T) {
	a := loginClient(t)
	awaitSurplusReady(t, a)
	resetFakes(t)

	charge := int64(2500)
	postSurplusScript(t, "a", fakesurplus.Script{Charge: &charge, ChargeIn: fakesurplus.ChargeRequests})
	before, _ := existingCostLogIDs(t, a, "sp")

	wantStatus(t, chat(t, chatBody("sp/m1", false)), http.StatusOK)

	row := awaitNewCostLog(t, a, "sp", before)
	var detail costLogEntry
	eventually(t, 15*time.Second, "non-stream charge settled via /v1/requests", func() bool {
		detail = getCostLogByID(t, a, row.ID)
		return detail.ActualState != nil && *detail.ActualState == "exact"
	})
	wantCostNear(t, "actual_cost_usd", detail.ActualCostUSD, 0.0025)
	if reqs := surplusRequests(t, "a"); len(reqs) != 1 {
		t.Errorf("/v1/requests lookups = %v, want 1", reqs)
	}
}

func TestSurplusNoChargeIsUnpriced(t *testing.T) {
	a := loginClient(t)
	awaitSurplusReady(t, a)
	resetFakes(t)

	postSurplusScript(t, "a", fakesurplus.Script{ChargeIn: fakesurplus.ChargeNone})
	before, _ := existingCostLogIDs(t, a, "sp")

	wantStatus(t, chat(t, chatBody("sp/m1", false)), http.StatusOK)

	row := awaitNewCostLog(t, a, "sp", before)
	detail := getCostLogByID(t, a, row.ID)
	if detail.ActualCostUSD != nil {
		t.Fatalf("actual_cost_usd = %v, want nil", *detail.ActualCostUSD)
	}
	wantState(t, "actual_state", detail.ActualState, "unpriced")

	// Wait for the /v1/requests lookup to complete (it returns no charge) and verify the row stays unpriced, never 0.
	eventually(t, 10*time.Second, "/v1/requests lookup ran for charge_in=none", func() bool {
		return len(surplusRequests(t, "a")) == 1
	})
	time.Sleep(500 * time.Millisecond)
	detail = getCostLogByID(t, a, row.ID)
	if detail.ActualCostUSD != nil {
		t.Fatalf("actual_cost_usd after lookup = %v, want nil", *detail.ActualCostUSD)
	}
	wantState(t, "actual_state", detail.ActualState, "unpriced")
}

func TestSurplusErrorsCool(t *testing.T) {
	a := loginClient(t)
	awaitSurplusReady(t, a)
	resetFakes(t)
	t.Cleanup(func() { resetFakes(t) })
	awaitNoSurplusCooling(t, a)
	defer awaitNoSurplusCooling(t, a)

	// 503 no_healthy_sellers cools sp/m1; Retry-After keeps the cooldown long enough to observe and expires quickly.
	postSurplusScript(t, "a", fakesurplus.Script{
		Error: &fakesurplus.ScriptedError{
			Status:     http.StatusServiceUnavailable,
			Code:       "no_healthy_sellers",
			RetryAfter: "6",
		},
	})
	wantStatus(t, chat(t, chatBody("sp/m1", false)), http.StatusServiceUnavailable)
	eventually(t, 15*time.Second, "sp/m1 in /api/cooling after 503", func() bool {
		return hasCooling(coolingList(t, a), "sp", "m1")
	})

	// 402 insufficient_credit cools sp/* across the whole provider.
	zero := "0"
	postSurplusScript(t, "a", fakesurplus.Script{
		Balance: &zero,
		Error: &fakesurplus.ScriptedError{
			Status: http.StatusPaymentRequired,
			Code:   "insufficient_credit",
		},
	})
	wantStatus(t, chat(t, chatBody("sp/m1", false)), http.StatusPaymentRequired)
	eventually(t, 15*time.Second, "sp/* in /api/cooling after 402", func() bool {
		return hasCooling(coolingList(t, a), "sp", "*")
	})

	// Topping up credit and refreshing Surplus balance lifts sp/* at once.
	toppedUp := "5000000"
	postSurplusScript(t, "a", fakesurplus.Script{Balance: &toppedUp})
	queued, skipped := refreshQuota(t, a, "sp")
	if !slices.Equal(queued, []string{"sp"}) || len(skipped) != 0 {
		t.Fatalf("refreshQuota(sp) = queued %v skipped %v, want [sp] []", queued, skipped)
	}
	eventually(t, 10*time.Second, "sp/* lifted from /api/cooling", func() bool {
		return !hasCooling(coolingList(t, a), "sp", "*")
	})
}

func TestSurplusMarketAndBalance(t *testing.T) {
	a := loginClient(t)
	awaitSurplusReady(t, a)

	var mkt providerMarketResponse
	decodeJSON(t, a.must(http.MethodGet, "/api/providers/sp/market", "", http.StatusOK), &mkt)
	if mkt.FetchedAt == nil {
		t.Fatal("GET /api/providers/sp/market fetched_at = nil")
	}
	if mkt.Error != nil {
		t.Errorf("GET /api/providers/sp/market error = %q, want nil", *mkt.Error)
	}
	foundM1 := false
	for _, m := range mkt.Models {
		if m.Model != "m1" {
			continue
		}
		foundM1 = true
		wantCostNear(t, "m1.input", m.Input, 2.1)
		wantCostNear(t, "m1.output", m.Output, 10.5)
		wantCostNear(t, "m1.direct_input", m.DirectInput, 3.0)
		wantCostNear(t, "m1.direct_output", m.DirectOutput, 15.0)
		if m.HealthySellers != 3 {
			t.Errorf("m1.healthy_sellers = %d, want 3", m.HealthySellers)
		}
		wantCostNear(t, "m1.discount_pct", m.DiscountPct, 30)
	}
	if !foundM1 {
		t.Fatalf("GET /api/providers/sp/market models = %+v, want m1", mkt.Models)
	}

	var q quotaBalancesResponse
	decodeJSON(t, a.must(http.MethodGet, "/api/quota", "", http.StatusOK), &q)
	foundSP := false
	for _, b := range q.Balances {
		if b.Provider != "sp" {
			continue
		}
		foundSP = true
		if b.CreditUSD <= 0 {
			t.Errorf("sp credit_usd = %v, want > 0", b.CreditUSD)
		}
		if b.CheckedAt.IsZero() {
			t.Error("sp checked_at is zero")
		}
		if b.Error != nil {
			t.Errorf("sp balance error = %q, want nil", *b.Error)
		}
	}
	if !foundSP {
		t.Fatalf("GET /api/quota balances = %+v, want sp", q.Balances)
	}
}

func TestSurplusFloorFallback(t *testing.T) {
	a := loginClient(t)
	awaitSurplusReady(t, a)
	resetFakes(t)
	t.Cleanup(func() { resetFakes(t) })
	awaitNoSurplusCooling(t, a)

	eventually(t, 15*time.Second, "sp-chat chain includes sp/m1", func() bool {
		var ch struct {
			Targets []struct {
				Provider     string     `json:"provider"`
				Model        string     `json:"model"`
				CoolingUntil *time.Time `json:"cooling_until"`
			} `json:"targets"`
		}
		decodeJSON(t, a.must(http.MethodGet, "/api/aliases/sp-chat/chain", "", http.StatusOK), &ch)
		return len(ch.Targets) == 2 && ch.Targets[0].Provider == "sp" && ch.Targets[0].Model == "m1" && ch.Targets[0].CoolingUntil == nil
	})

	postSurplusScript(t, "a", fakesurplus.Script{
		Error: &fakesurplus.ScriptedError{
			Status: http.StatusNotFound,
			Code:   "minimum_discount_not_met",
			Count:  1,
		},
	})

	rep := chat(t, chatBody("sp-chat", false))
	wantStatus(t, rep, http.StatusOK)
	wantHeader(t, rep, "X-Remora-Alias", "sp-chat")
	wantHeader(t, rep, "X-Remora-Served-By", "up-a/m1")
	wantHeader(t, rep, "X-Remora-Fallback", "true")

	if paths := surplusPaths(t, "a"); !slices.Contains(paths, "/min30/v1/chat/completions") {
		t.Errorf("paths = %v, want /min30/v1/chat/completions before fallback", paths)
	}
	eventually(t, 15*time.Second, "sp/m1 in /api/cooling after 404 minimum_discount_not_met", func() bool {
		return hasCooling(coolingList(t, a), "sp", "m1")
	})
}
