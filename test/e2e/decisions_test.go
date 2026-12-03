//go:build e2e

package e2e

import (
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/47vigen/remora/test/fakes/control"
)

func TestDecisions(t *testing.T) {
	resetFakes(t)
	quota := control.Step{
		Status: http.StatusTooManyRequests,
		Body:   `{"detail":{"error_type":"insufficient_quota","message":"free allowance used"}}`,
	}
	// One failure for each of the two calls below.
	script(t, "ts-a", control.RouteTypeSafeSystemOne, control.Script{Steps: []control.Step{quota, quota}})

	rep := doV1(t, http.MethodPost, "/v1/systemone", keyFull, map[string]any{
		"model": "jev",
		"state": "The parcel arrived two days late. " + persian,
		"questions": map[string]any{
			"late": map[string]any{"type": "noul", "instructions": "Did the parcel arrive late?"},
		},
	})
	wantStatus(t, rep, http.StatusOK)
	var native struct {
		Model   string `json:"model"`
		Answers map[string]struct {
			Type string   `json:"type"`
			Noul *float64 `json:"noul"`
		} `json:"answers"`
	}
	decodeJSON(t, rep.Body, &native)
	if a, ok := native.Answers["late"]; !ok || a.Type != "noul" || a.Noul == nil || *a.Noul != control.DefaultNoul {
		t.Errorf("systemone body %s, want the fake's native noul answer for \"late\"", rep.Body)
	}
	wantHeader(t, rep, "X-Remora-Alias", "jev")
	wantHeader(t, rep, "X-Remora-Served-By", "ts-b/jev")

	rep = doV1(t, http.MethodPost, "/v1/decisions", keyFull, map[string]any{
		"model": "jev",
		"input": "The parcel arrived two days late. " + persian,
		"questions": []map[string]any{{
			"type": "predicate", "name": "late", "instructions": "Did the parcel arrive late?",
			"criteria": map[string]any{"true": "it arrived after the promised day", "false": "it arrived on time"},
		}},
	})
	wantStatus(t, rep, http.StatusOK)
	var decision struct {
		Answers []struct {
			Type        string   `json:"type"`
			Probability *float64 `json:"probability"`
		} `json:"answers"`
	}
	decodeJSON(t, rep.Body, &decision)
	if len(decision.Answers) != 1 || decision.Answers[0].Type != "predicate" {
		t.Errorf("decisions body %s, want one predicate answer", rep.Body)
	}
	wantHeader(t, rep, "X-Remora-Alias", "jev")
	wantHeader(t, rep, "X-Remora-Served-By", "ts-b/jev")
	wantHeader(t, rep, "X-Remora-Fallback", "true")

	if n := len(received(t, "ts-a", control.RouteTypeSafeSystemOne)); n != 2 {
		t.Errorf("ts-a got %d systemone requests, want 2", n)
	}
	if n := len(received(t, "ts-b", control.RouteTypeSafeSystemOne)); n != 2 {
		t.Errorf("ts-b got %d systemone requests, want 2", n)
	}
}

// TestDecisionsBareModelNoReservedCatalogFallback verifies that a bare model with "/" and "~" served by one provider
// (sorting after remora-oauth and remora-soniox) produces exactly one log row on success and one log row on upstream
// error — never bogus catalog attempts or fallbacks onto remora-oauth or remora-soniox.
func TestDecisionsBareModelNoReservedCatalogFallback(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)

	const (
		provName  = "z-decider"
		bareModel = "~acme/decider-latest"
	)

	// Script z-decider's /v1/models to list only bareModel so it is the sole provider serving it.
	script(t, provName, control.RouteModels, control.Script{
		Steps: []control.Step{{
			Body: mustJSON(t, map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": bareModel, "object": "model"}},
				"models": []map[string]any{{"name": bareModel}},
			}),
		}},
		Repeat: true,
	})

	a.must(http.MethodPost, "/api/providers", mustJSON(t, map[string]any{
		"name":                  provName,
		"kind":                  "typesafe-compatible",
		"base_url":              "http://fakes:9090/u/" + provName,
		"allow_private_network": true,
		"keys":                  []map[string]any{{"name": "main", "value": upstreamKeyOne}},
	}), http.StatusCreated)
	t.Cleanup(func() {
		_, _ = a.do(http.MethodDelete, "/api/providers/"+provName, "")
	})

	eventually(t, 10*time.Second, "z-decider catalog lists "+bareModel, func() bool {
		var mods struct {
			Models []string `json:"models"`
		}
		decodeJSON(t, a.must(http.MethodGet, "/api/providers/"+provName+"/models", "", http.StatusOK), &mods)
		return slices.Contains(mods.Models, provName+"/"+bareModel)
	})

	type logRow struct {
		ID       string `json:"id"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
		Status   string `json:"status"`
	}
	queryRows := func(since time.Time) []logRow {
		var out struct {
			Items []logRow `json:"items"`
		}
		q := url.Values{
			"from":  {since.UTC().Format(time.RFC3339Nano)},
			"limit": {"50"},
		}
		decodeJSON(t, a.must(http.MethodGet, "/api/logs?"+q.Encode(), "", http.StatusOK), &out)
		var matched []logRow
		for _, r := range out.Items {
			if r.Model == bareModel || r.Provider == "oauth" || r.Provider == "soniox" || r.Provider == "~acme" {
				matched = append(matched, r)
			}
		}
		return matched
	}

	reqBody := map[string]any{
		"model": bareModel,
		"input": "Did the parcel arrive late?",
		"questions": []map[string]any{{
			"type": "predicate", "name": "late", "instructions": "Did the parcel arrive late?",
			"criteria": map[string]any{"true": "it arrived late", "false": "it arrived on time"},
		}},
	}

	// 1. Success path: one log row on z-decider, zero oauth/soniox errors.
	tStart := time.Now().Add(-time.Second)
	rep := doV1(t, http.MethodPost, "/v1/decisions", keyFull, reqBody)
	wantStatus(t, rep, http.StatusOK)
	wantHeader(t, rep, "X-Remora-Served-By", provName+"/"+bareModel)

	var rows []logRow
	eventually(t, 10*time.Second, "success log row for "+bareModel, func() bool {
		rows = queryRows(tStart)
		return len(rows) >= 1
	})
	// Give async log writer a beat to flush any extra rows if a fallback had been tried.
	time.Sleep(300 * time.Millisecond)
	rows = queryRows(tStart)
	if len(rows) != 1 || rows[0].Provider != provName || rows[0].Model != bareModel || rows[0].Status != "success" {
		t.Fatalf("success rows = %+v, want exactly 1 row {provider:%s model:%s status:success}", rows, provName, bareModel)
	}

	// 2. Error path: z-decider returns 500; if inferred fallbacks existed, oauth/soniox would be tried too.
	once(t, provName, control.RouteTypeSafeSystemOne, control.Step{
		Status: http.StatusInternalServerError,
		Body:   `{"error":{"message":"boom"}}`,
	})
	rep = doV1(t, http.MethodPost, "/v1/decisions", keyFull, reqBody)
	if rep.Status == http.StatusOK {
		t.Fatalf("error path status = 200, want error; body = %s", rep.Body)
	}
	eventually(t, 10*time.Second, "error log row for "+bareModel, func() bool {
		rows = queryRows(tStart)
		return len(rows) >= 2
	})
	time.Sleep(300 * time.Millisecond)
	rows = queryRows(tStart)
	if len(rows) != 2 {
		t.Fatalf("after 1 success + 1 error, rows = %+v (len %d), want 2 (no oauth/soniox fallbacks)", rows, len(rows))
	}
	for _, r := range rows {
		if r.Provider != provName || r.Model != bareModel {
			t.Errorf("unexpected row %+v: want provider %s, model %s", r, provName, bareModel)
		}
	}
}
