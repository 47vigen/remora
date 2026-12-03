//go:build e2e

package e2e

import (
	"math"
	"net/http"
	"net/url"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/47vigen/remora/test/fakes/control"
)

type costLogEntry struct {
	ID                string   `json:"id"`
	Provider          string   `json:"provider"`
	Model             string   `json:"model"`
	Status            string   `json:"status"`
	ActualCostUSD     *float64 `json:"actual_cost_usd"`
	EquivalentCostUSD *float64 `json:"equivalent_cost_usd"`
	SavingUSD         *float64 `json:"saving_usd"`
	ActualState       *string  `json:"actual_state"`
	EquivalentState   *string  `json:"equivalent_state"`
}

type costStatsResponse struct {
	Summary struct {
		Requests          int     `json:"requests"`
		ActualCostUSD     float64 `json:"actual_cost_usd"`
		EquivalentCostUSD float64 `json:"equivalent_cost_usd"`
		SavingUSD         float64 `json:"saving_usd"`
		Unpriced          struct {
			Actual     int `json:"actual"`
			Equivalent int `json:"equivalent"`
		} `json:"unpriced"`
	} `json:"summary"`
}

func costLogs(t *testing.T, a *admin, provider string) ([]costLogEntry, int) {
	t.Helper()
	raw := a.must(http.MethodGet, "/api/logs?"+url.Values{"provider": {provider}, "limit": {"50"}}.Encode(), "", http.StatusOK)
	var page struct {
		Items []costLogEntry `json:"items"`
		Total int            `json:"total"`
	}
	decodeJSON(t, raw, &page)
	return page.Items, page.Total
}

func existingCostLogIDs(t *testing.T, a *admin, provider string) (map[string]bool, int) {
	t.Helper()
	items, total := costLogs(t, a, provider)
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		seen[it.ID] = true
	}
	return seen, total
}

func awaitNewCostLog(t *testing.T, a *admin, provider string, before map[string]bool) costLogEntry {
	t.Helper()
	var found costLogEntry
	eventually(t, 15*time.Second, "cost log entry for "+provider, func() bool {
		items, _ := costLogs(t, a, provider)
		for _, it := range items {
			if before[it.ID] {
				continue
			}
			if it.ActualState != nil && it.EquivalentState != nil {
				found = it
				return true
			}
		}
		return false
	})
	return found
}

func fetchProviderStats(t *testing.T, a *admin, provider string) costStatsResponse {
	t.Helper()
	raw := a.must(http.MethodGet, "/api/stats?"+url.Values{"provider": {provider}}.Encode(), "", http.StatusOK)
	var st costStatsResponse
	decodeJSON(t, raw, &st)
	return st
}

func scriptChatUsage(t *testing.T, upstream, model string, usage map[string]any) {
	t.Helper()
	body := mustJSON(t, map[string]any{
		"id":      "chatcmpl-cost",
		"object":  "chat.completion",
		"created": control.DefaultCreated,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": "ok"},
			"finish_reason": "stop",
		}},
		"usage": usage,
	})
	once(t, upstream, control.RouteOpenAIChat, control.Step{Body: body})
}

func wantCostNear(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %.9f", name, want)
	}
	if math.Abs(*got-want) > 1e-9 {
		t.Errorf("%s = %.12f, want %.12f", name, *got, want)
	}
}

func wantState(t *testing.T, name string, got *string, want string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %q", name, want)
	}
	if *got != want {
		t.Errorf("%s = %q, want %q", name, *got, want)
	}
}

func TestCostUpstreamChargeIsExact(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)
	before, _ := existingCostLogIDs(t, a, "cost-a")

	scriptChatUsage(t, "cost-a", "gpt-x1", map[string]any{
		"prompt_tokens":     1000,
		"completion_tokens": 100,
		"total_tokens":      1100,
		"cost":              0.0123,
	})
	wantStatus(t, chat(t, chatBody("cost", false)), http.StatusOK)

	row := awaitNewCostLog(t, a, "cost-a", before)
	wantActual := 0.0123
	wantEquiv := (1000.0*2 + 100.0*8) / 1e6
	wantCostNear(t, "actual_cost_usd", row.ActualCostUSD, wantActual)
	wantState(t, "actual_state", row.ActualState, "exact")
	wantCostNear(t, "equivalent_cost_usd", row.EquivalentCostUSD, wantEquiv)
	wantState(t, "equivalent_state", row.EquivalentState, "exact")
	wantCostNear(t, "saving_usd", row.SavingUSD, wantEquiv-wantActual)
}

func TestCostCacheClassesSurvive(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)
	before, _ := existingCostLogIDs(t, a, "cost-a")

	// Under default compose (content logging off), token_usage survives on the log row.
	// OpenAI-compatible prompt_tokens_details uses cached_tokens (reads) and cache_write_tokens (writes).
	scriptChatUsage(t, "cost-a", "gpt-x1", map[string]any{
		"prompt_tokens":     1000,
		"completion_tokens": 100,
		"total_tokens":      1100,
		"prompt_tokens_details": map[string]any{
			"cached_tokens":      600,
			"cache_write_tokens": 100,
		},
	})
	wantStatus(t, chat(t, chatBody("cost", false)), http.StatusOK)

	row := awaitNewCostLog(t, a, "cost-a", before)
	wantEquiv := ((1000.0-600.0-100.0)*2 + 100.0*8 + 600.0*0.5 + 100.0*2.5) / 1e6
	wantCostNear(t, "equivalent_cost_usd", row.EquivalentCostUSD, wantEquiv)
	wantState(t, "equivalent_state", row.EquivalentState, "exact")
	wantCostNear(t, "actual_cost_usd", row.ActualCostUSD, wantEquiv)
	wantState(t, "actual_state", row.ActualState, "estimated")
}

func TestCostCatalogueEstimate(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)
	before, _ := existingCostLogIDs(t, a, "cost-b")

	scriptChatUsage(t, "cost-b", "m1", map[string]any{
		"prompt_tokens":     1000,
		"completion_tokens": 100,
		"total_tokens":      1100,
	})
	wantStatus(t, chat(t, chatBody("cost-b/m1", false)), http.StatusOK)

	row := awaitNewCostLog(t, a, "cost-b", before)
	wantEquiv := (1000.0*2 + 100.0*8) / 1e6
	wantCostNear(t, "equivalent_cost_usd", row.EquivalentCostUSD, wantEquiv)
	wantState(t, "equivalent_state", row.EquivalentState, "exact")
	wantCostNear(t, "actual_cost_usd", row.ActualCostUSD, wantEquiv)
	wantState(t, "actual_state", row.ActualState, "estimated")
}

func TestCostUnpricedNotZero(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)
	before, beforeTotal := existingCostLogIDs(t, a, "up-c")
	var beforeStats costStatsResponse
	eventually(t, 15*time.Second, "baseline stats for up-c", func() bool {
		beforeStats = fetchProviderStats(t, a, "up-c")
		return beforeStats.Summary.Requests >= beforeTotal
	})

	wantStatus(t, chat(t, chatBody("up-c/m1", false)), http.StatusOK)

	row := awaitNewCostLog(t, a, "up-c", before)
	if row.ActualCostUSD != nil {
		t.Errorf("actual_cost_usd = %v, want nil", *row.ActualCostUSD)
	}
	if row.EquivalentCostUSD != nil {
		t.Errorf("equivalent_cost_usd = %v, want nil", *row.EquivalentCostUSD)
	}
	if row.SavingUSD != nil {
		t.Errorf("saving_usd = %v, want nil", *row.SavingUSD)
	}
	wantState(t, "actual_state", row.ActualState, "unpriced")
	wantState(t, "equivalent_state", row.EquivalentState, "unpriced")

	var afterStats costStatsResponse
	eventually(t, 15*time.Second, "unpriced stats for up-c", func() bool {
		afterStats = fetchProviderStats(t, a, "up-c")
		return afterStats.Summary.Requests >= beforeStats.Summary.Requests+1
	})
	if got, want := afterStats.Summary.Unpriced.Actual, beforeStats.Summary.Unpriced.Actual+1; got != want {
		t.Errorf("stats unpriced.actual = %d, want %d", got, want)
	}
	if got, want := afterStats.Summary.Unpriced.Equivalent, beforeStats.Summary.Unpriced.Equivalent+1; got != want {
		t.Errorf("stats unpriced.equivalent = %d, want %d", got, want)
	}
}

func TestCostBillingRoundTrip(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)

	type billingItem struct {
		Provider      string   `json:"provider"`
		Mode          string   `json:"mode"`
		MonthlyFeeUSD *float64 `json:"monthly_fee_usd,omitempty"`
	}
	var initial struct {
		Items []billingItem `json:"items"`
	}
	decodeJSON(t, a.must(http.MethodGet, "/api/billing", "", http.StatusOK), &initial)
	t.Cleanup(func() {
		a.must(http.MethodPut, "/api/billing", mustJSON(t, map[string]any{"items": initial.Items}), http.StatusOK)
	})

	updated := make([]billingItem, 0, len(initial.Items)+1)
	foundUpC := false
	for _, it := range initial.Items {
		if it.Provider == "up-c" {
			updated = append(updated, billingItem{Provider: "up-c", Mode: "free"})
			foundUpC = true
			continue
		}
		updated = append(updated, it)
	}
	if !foundUpC {
		updated = append(updated, billingItem{Provider: "up-c", Mode: "free"})
	}
	a.must(http.MethodPut, "/api/billing", mustJSON(t, map[string]any{"items": updated}), http.StatusOK)

	before, beforeTotal := existingCostLogIDs(t, a, "up-c")
	var beforeStats costStatsResponse
	eventually(t, 15*time.Second, "baseline stats before free call on up-c", func() bool {
		beforeStats = fetchProviderStats(t, a, "up-c")
		return beforeStats.Summary.Requests >= beforeTotal
	})

	wantStatus(t, chat(t, chatBody("up-c/m1", false)), http.StatusOK)

	row := awaitNewCostLog(t, a, "up-c", before)
	wantCostNear(t, "actual_cost_usd", row.ActualCostUSD, 0)
	wantState(t, "actual_state", row.ActualState, "exact")
	if row.EquivalentCostUSD != nil {
		t.Errorf("equivalent_cost_usd = %v, want nil", *row.EquivalentCostUSD)
	}
	wantState(t, "equivalent_state", row.EquivalentState, "unpriced")

	// Wait for the feed to record this row before t.Cleanup restores billing.
	eventually(t, 15*time.Second, "stats ingest free row for up-c", func() bool {
		return fetchProviderStats(t, a, "up-c").Summary.Requests >= beforeStats.Summary.Requests+1
	})

	exported := a.must(http.MethodGet, "/api/config/export", "", http.StatusOK)
	var doc struct {
		Providers []struct {
			Name    string `yaml:"name"`
			Billing string `yaml:"billing"`
		} `yaml:"providers"`
	}
	if err := yaml.Unmarshal(exported, &doc); err != nil {
		t.Fatalf("decode exported yaml: %v\n%s", err, exported)
	}
	var upCBilling string
	for _, p := range doc.Providers {
		if p.Name == "up-c" {
			upCBilling = p.Billing
			break
		}
	}
	if upCBilling != "free" {
		t.Errorf("exported up-c billing = %q, want free\n%s", upCBilling, exported)
	}
}

func TestCostTypesafeAndFreeUpstreamChargeIsExact(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)

	// 1. typesafe-compatible returning positive usage.cost on a model absent from models.dev.
	beforeTS, _ := existingCostLogIDs(t, a, "ts-a")
	once(t, "ts-a", control.RouteTypeSafeSystemOne, control.Step{
		Body: mustJSON(t, map[string]any{
			"model": "jev",
			"answers": map[string]any{
				"ok": map[string]any{"type": "noul", "noul": 0.9},
			},
			"usage": map[string]any{
				"input_tokens":  200,
				"output_tokens": 0,
				"cost":          0.00042,
			},
		}),
	})
	rep := doV1(t, http.MethodPost, "/v1/systemone", keyFull, map[string]any{
		"model": "jev",
		"state": "check cost",
		"questions": map[string]any{
			"ok": map[string]any{"type": "noul", "instructions": "is it ok?"},
		},
	})
	wantStatus(t, rep, http.StatusOK)

	row := awaitNewCostLog(t, a, "ts-a", beforeTS)
	wantCostNear(t, "typesafe positive actual_cost_usd", row.ActualCostUSD, 0.00042)
	wantState(t, "typesafe positive actual_state", row.ActualState, "exact")
	wantState(t, "typesafe positive equivalent_state", row.EquivalentState, "unpriced")

	// 2. typesafe-compatible :free model returning usage.cost: 0 must record actual = 0 exact, not unpriced.
	beforeTS[row.ID] = true
	once(t, "ts-a", control.RouteTypeSafeSystemOne, control.Step{
		Body: mustJSON(t, map[string]any{
			"model": "jev",
			"answers": map[string]any{
				"ok": map[string]any{"type": "noul", "noul": 0.1},
			},
			"usage": map[string]any{
				"input_tokens":  200,
				"output_tokens": 0,
				"cost":          0,
			},
		}),
	})
	rep = doV1(t, http.MethodPost, "/v1/systemone", keyFull, map[string]any{
		"model": "jev",
		"state": "check free cost",
		"questions": map[string]any{
			"ok": map[string]any{"type": "noul", "instructions": "is it ok?"},
		},
	})
	wantStatus(t, rep, http.StatusOK)

	rowFree := awaitNewCostLog(t, a, "ts-a", beforeTS)
	wantCostNear(t, "typesafe free actual_cost_usd", rowFree.ActualCostUSD, 0)
	wantState(t, "typesafe free actual_state", rowFree.ActualState, "exact")
	wantState(t, "typesafe free equivalent_state", rowFree.EquivalentState, "unpriced")

	// 3. openai-compatible returning usage.cost: 0 must also record actual = 0 exact.
	beforeChat, _ := existingCostLogIDs(t, a, "cost-a")
	scriptChatUsage(t, "cost-a", "gpt-x1", map[string]any{
		"prompt_tokens":     1000,
		"completion_tokens": 100,
		"total_tokens":      1100,
		"cost":              0,
	})
	wantStatus(t, chat(t, chatBody("cost", false)), http.StatusOK)

	rowChatFree := awaitNewCostLog(t, a, "cost-a", beforeChat)
	wantCostNear(t, "openai-compatible free actual_cost_usd", rowChatFree.ActualCostUSD, 0)
	wantState(t, "openai-compatible free actual_state", rowChatFree.ActualState, "exact")
}
