//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/47vigen/remora/test/fakes/control"
)

type costChainMember struct {
	Ref                 string   `json:"ref"`
	State               string   `json:"state"`
	EffectiveUsdPerMtok *float64 `json:"effective_usd_per_mtok"`
}

type costChainResponse struct {
	Targets []struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	} `json:"targets"`
	Cost *struct {
		MixSource string            `json:"mix_source"`
		Pick      *string           `json:"pick"`
		Reason    string            `json:"reason"`
		Members   []costChainMember `json:"members"`
	} `json:"cost"`
}

func chatCostWithHeaders(t *testing.T, model string, headers map[string]string, userMsg string) reply {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"model":    model,
		"stream":   false,
		"messages": []map[string]string{{"role": "user", "content": userMsg}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, remoraURL(t, "/v1/chat/completions"), bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+keyFull)
	for k, v := range headers {
		req.Header[k] = []string{v}
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	rep := reply{Status: resp.StatusCode, Header: resp.Header, Body: out}
	checkLeaks(t, "POST /v1/chat/completions", rep)
	return rep
}

func surplusHeaders(t *testing.T, name string) []http.Header {
	t.Helper()
	code, body := get(t, fakesURL(t, "/_control/surplus/"+name+"/headers"))
	if code != http.StatusOK {
		t.Fatalf("GET /_control/surplus/%s/headers = %d: %s", name, code, body)
	}
	var hdrs []http.Header
	decodeJSON(t, body, &hdrs)
	return hdrs
}

// awaitCostE2EReady waits for the Surplus market snapshot and the subsequent reconciler sync
// that compiles cost-e2e's rules and pushes sp-plain/model-cheap to the front.
func awaitCostE2EReady(t *testing.T, a *admin) {
	t.Helper()
	awaitSurplusReady(t, a)
	eventually(t, 15*time.Second, "cost-e2e chain view picks sp-plain/model-cheap", func() bool {
		var ch costChainResponse
		decodeJSON(t, a.must(http.MethodGet, "/api/aliases/cost-e2e/chain", "", http.StatusOK), &ch)
		return ch.Cost != nil && ch.Cost.Pick != nil && *ch.Cost.Pick == "sp-plain/model-cheap"
	})
	eventually(t, 15*time.Second, "cost-e2e proxy routes to sp-plain/model-cheap", func() bool {
		rep := chatCostWithHeaders(t, "cost-e2e", map[string]string{
			"X-Session-ID": fmt.Sprintf("cost-warmup-%d", time.Now().UnixNano()),
		}, "warmup")
		return rep.Status == http.StatusOK && rep.Header.Get("X-Remora-Served-By") == "sp-plain/model-cheap"
	})
}

func TestCostPicksCheapest(t *testing.T) {
	a := loginClient(t)
	awaitCostE2EReady(t, a)
	resetFakes(t)

	for i := range 3 {
		rep := chatCostWithHeaders(t, "cost-e2e", map[string]string{
			"X-Session-ID": fmt.Sprintf("cost-picks-%d", i),
		}, "hi")
		wantStatus(t, rep, http.StatusOK)
		wantHeader(t, rep, "X-Remora-Alias", "cost-e2e")
		wantHeader(t, rep, "X-Remora-Served-By", "sp-plain/model-cheap")
	}
}

func TestCostSticky(t *testing.T) {
	a := loginClient(t)
	awaitCostE2EReady(t, a)
	resetFakes(t)

	const sess = "cost-sticky-session"
	rep1 := chatCostWithHeaders(t, "cost-e2e", map[string]string{"X-Session-ID": sess}, "turn 1")
	wantStatus(t, rep1, http.StatusOK)
	first := rep1.Header.Get("X-Remora-Served-By")
	if first == "" {
		t.Fatal("turn 1 X-Remora-Served-By is empty")
	}

	rep2 := chatCostWithHeaders(t, "cost-e2e", map[string]string{"X-Session-ID": sess}, "turn 2")
	wantStatus(t, rep2, http.StatusOK)
	wantHeader(t, rep2, "X-Remora-Served-By", first)
}

func TestCostChainView(t *testing.T) {
	a := loginClient(t)
	awaitSurplusReady(t, a)

	var raw []byte
	var ch costChainResponse
	eventually(t, 15*time.Second, "cost-e2e chain view ready", func() bool {
		raw = a.must(http.MethodGet, "/api/aliases/cost-e2e/chain", "", http.StatusOK)
		decodeJSON(t, raw, &ch)
		return ch.Cost != nil && ch.Cost.Pick != nil && *ch.Cost.Pick == "sp-plain/model-cheap"
	})

	if ch.Cost.MixSource != "default" {
		t.Errorf("cost.mix_source = %q, want default", ch.Cost.MixSource)
	}
	if ch.Cost.Reason == "" {
		t.Error("cost.reason is empty")
	}
	if len(ch.Cost.Members) != 3 {
		t.Fatalf("len(cost.members) = %d, want 3: %+v", len(ch.Cost.Members), ch.Cost.Members)
	}
	wantOrder := []string{"sp-plain/model-cheap", "sp-plain/model-dear", "up-a/m1"}
	gotOrder := []string{ch.Cost.Members[0].Ref, ch.Cost.Members[1].Ref, ch.Cost.Members[2].Ref}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Errorf("cost.members order = %v, want %v", gotOrder, wantOrder)
	}
	if ch.Cost.Members[0].State != "priced" || ch.Cost.Members[0].EffectiveUsdPerMtok == nil || *ch.Cost.Members[0].EffectiveUsdPerMtok <= 0 {
		t.Errorf("cheap member = %+v, want priced with positive effective_usd_per_mtok", ch.Cost.Members[0])
	}
	if ch.Cost.Members[1].State != "priced" || ch.Cost.Members[1].EffectiveUsdPerMtok == nil || *ch.Cost.Members[1].EffectiveUsdPerMtok <= *ch.Cost.Members[0].EffectiveUsdPerMtok {
		t.Errorf("dear member = %+v, want priced more expensive than cheap", ch.Cost.Members[1])
	}
	if ch.Cost.Members[2].State != "unpriced" || ch.Cost.Members[2].EffectiveUsdPerMtok != nil {
		t.Errorf("up-a/m1 member = %+v, want unpriced with nil effective_usd_per_mtok", ch.Cost.Members[2])
	}

	var doc struct {
		Cost struct {
			Members []map[string]any `json:"members"`
		} `json:"cost"`
	}
	decodeJSON(t, raw, &doc)
	for _, m := range doc.Cost.Members {
		if m["ref"] != "up-a/m1" {
			continue
		}
		if _, exists := m["effective_usd_per_mtok"]; exists {
			t.Errorf("up-a/m1 raw JSON has effective_usd_per_mtok key: %v", m)
		}
	}
}

func TestCostFirstHeaderNeverReachesUpstream(t *testing.T) {
	a := loginClient(t)
	awaitCostE2EReady(t, a)
	resetFakes(t)

	for i, name := range []string{"X-Remora-First", "x-remora-first", "X-REMORA-FIRST"} {
		rep := chatCostWithHeaders(t, "cost-e2e", map[string]string{
			"X-Session-ID": fmt.Sprintf("cost-first-%d", i),
			name:           "sp-plain/model-dear",
		}, "hi")
		wantStatus(t, rep, http.StatusOK)
		wantHeader(t, rep, "X-Remora-Served-By", "sp-plain/model-cheap")
	}

	paths := surplusPaths(t, "a")
	chatCalls := 0
	for _, p := range paths {
		if p == "/v1/chat/completions" {
			chatCalls++
		}
	}
	if chatCalls != 3 {
		t.Errorf("surplus /v1/chat/completions calls = %d (paths=%v), want 3", chatCalls, paths)
	}
	for i, hdr := range surplusHeaders(t, "a") {
		for h := range hdr {
			if strings.EqualFold(h, "X-Remora-First") {
				t.Errorf("surplus request %d received %s: %q", i, h, hdr[h])
			}
		}
	}
	if got := received(t, "a", control.RouteOpenAIChat); len(got) != 0 {
		t.Errorf("up-a unexpectedly received %d chat requests", len(got))
	}
}
