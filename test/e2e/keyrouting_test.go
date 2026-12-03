//go:build e2e

package e2e

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/47vigen/remora/test/e2e/fakesctl"
	"github.com/47vigen/remora/test/fakes/control"
)

const (
	upstreamKeyOne = "e2e-upstream-key"
	upstreamKeyTwo = "e2e-upstream-key-2"
)

type providerKeyView struct {
	Name           string `json:"name"`
	State          string `json:"state"`
	DisabledReason string `json:"disabled_reason"`
	CoolingUntil   string `json:"cooling_until"`
}

type providerView struct {
	Name string            `json:"name"`
	Keys []providerKeyView `json:"keys"`
}

func bearerOf(r control.RecordedRequest) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func keyView(t *testing.T, p providerView, name string) (providerKeyView, bool) {
	t.Helper()
	for _, k := range p.Keys {
		if k.Name == name {
			return k, true
		}
	}
	return providerKeyView{}, false
}

func getProviderView(t *testing.T, a *admin, name string) providerView {
	t.Helper()
	var p providerView
	decodeJSON(t, a.must(http.MethodGet, "/api/providers/"+name, "", http.StatusOK), &p)
	return p
}

func enableKeyedTwo(t *testing.T, a *admin) providerView {
	t.Helper()
	var p providerView
	decodeJSON(t, a.must(http.MethodPost, "/api/providers/keyed/keys/two/enable", "", http.StatusOK), &p)
	return p
}

func TestPriorityPicksTopKey(t *testing.T) {
	resetFakes(t)
	for range 4 {
		rep := chat(t, chatBody("keyed/kp1", false))
		wantStatus(t, rep, http.StatusOK)
	}
	reqs := received(t, "keyed", control.RouteOpenAIChat)
	if len(reqs) != 4 {
		t.Fatalf("recorded %d requests, want 4", len(reqs))
	}
	for i, r := range reqs {
		if got := bearerOf(r); got != upstreamKeyTwo {
			t.Errorf("request %d bearer = %q, want %q", i, got, upstreamKeyTwo)
		}
	}
}

func TestRoundRobinAlternatesKeys(t *testing.T) {
	resetFakes(t)
	for range 4 {
		rep := chat(t, chatBody("keyed-rr/rr", false))
		wantStatus(t, rep, http.StatusOK)
	}
	reqs := received(t, "keyed-rr", control.RouteOpenAIChat)
	if len(reqs) != 4 {
		t.Fatalf("recorded %d requests, want 4", len(reqs))
	}
	counts := map[string]int{}
	for i, r := range reqs {
		b := bearerOf(r)
		counts[b]++
		if i > 0 && b == bearerOf(reqs[i-1]) {
			t.Errorf("request %d repeated bearer %q", i, b)
		}
	}
	if counts[upstreamKeyOne] != 2 || counts[upstreamKeyTwo] != 2 {
		t.Errorf("bearer counts = %v, want 2 each for %q and %q", counts, upstreamKeyOne, upstreamKeyTwo)
	}
}

func TestRandomUsesBothKeys(t *testing.T) {
	resetFakes(t)
	for range 40 {
		rep := chat(t, chatBody("keyed-rand/rd", false))
		wantStatus(t, rep, http.StatusOK)
	}
	reqs := received(t, "keyed-rand", control.RouteOpenAIChat)
	if len(reqs) != 40 {
		t.Fatalf("recorded %d requests, want 40", len(reqs))
	}
	seen := map[string]int{}
	for _, r := range reqs {
		seen[bearerOf(r)]++
	}
	if seen[upstreamKeyOne] == 0 || seen[upstreamKeyTwo] == 0 {
		t.Errorf("random only used bearers %v, want both %q and %q", seen, upstreamKeyOne, upstreamKeyTwo)
	}
}

func TestAuthFailureSkipsKeyAndDisablesIt(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)
	t.Cleanup(func() {
		resetFakes(t)
		enableKeyedTwo(t, a)
	})

	fakesctl.Script(t, fakesURL(t, ""), "keyed", control.RouteOpenAIChat, control.Script{
		Steps: []control.Step{{
			Status: http.StatusUnauthorized,
			Body:   `{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`,
		}},
		Repeat: true,
	}, fakesctl.Key(upstreamKeyTwo))

	rep := chat(t, chatBody("keyed/kp2", false))
	wantStatus(t, rep, http.StatusOK)
	wantHeader(t, rep, "X-Remora-Served-By", "keyed/kp2")
	wantHeader(t, rep, "X-Remora-Fallback", "false")

	reqs := received(t, "keyed", control.RouteOpenAIChat)
	if len(reqs) != 2 || bearerOf(reqs[0]) != upstreamKeyTwo || bearerOf(reqs[1]) != upstreamKeyOne {
		var bearers []string
		for _, r := range reqs {
			bearers = append(bearers, bearerOf(r))
		}
		t.Fatalf("bearers = %v, want [%s %s]", bearers, upstreamKeyTwo, upstreamKeyOne)
	}

	eventually(t, 5*time.Second, "key two disabled", func() bool {
		k, ok := keyView(t, getProviderView(t, a, "keyed"), "two")
		return ok && k.State == "disabled" && k.DisabledReason != ""
	})

	// Wait for the disabled state to finish propagating to the engine, then prove 3 consecutive requests never hit two.
	eventually(t, 5*time.Second, "engine skips disabled key two", func() bool {
		before := len(received(t, "keyed", control.RouteOpenAIChat))
		r := chat(t, chatBody("keyed/kp2", false))
		if r.Status != http.StatusOK {
			return false
		}
		after := received(t, "keyed", control.RouteOpenAIChat)[before:]
		return len(after) == 1 && bearerOf(after[0]) == upstreamKeyOne
	})

	before := len(received(t, "keyed", control.RouteOpenAIChat))
	for i := range 3 {
		r := chat(t, chatBody("keyed/kp2", false))
		wantStatus(t, r, http.StatusOK)
		after := received(t, "keyed", control.RouteOpenAIChat)[before:]
		if len(after) != i+1 || bearerOf(after[i]) != upstreamKeyOne {
			t.Fatalf("request %d after disable: recorded %+v, want only %s", i+1, after, upstreamKeyOne)
		}
	}

	resetFakes(t)
	enabled := enableKeyedTwo(t, a)
	k, ok := keyView(t, enabled, "two")
	if !ok || k.State != "active" || k.DisabledReason != "" {
		t.Fatalf("after enable: key two = %+v (found=%v), want state active and empty disabled_reason", k, ok)
	}
}

func TestKey429CoolsKeyNotMember(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)
	t.Cleanup(func() {
		resetFakes(t)
		enableKeyedTwo(t, a)
	})

	fakesctl.Script(t, fakesURL(t, ""), "keyed", control.RouteOpenAIChat, control.Script{
		Steps: []control.Step{{
			Status:  http.StatusTooManyRequests,
			Headers: map[string]string{"Retry-After": "6"},
			Body:    `{"error":{"type":"rate_limit_exceeded","message":"slow down"}}`,
		}},
		Repeat: true,
	}, fakesctl.Key(upstreamKeyTwo))

	rep := chat(t, chatBody("keyed-pair", false))
	wantStatus(t, rep, http.StatusOK)
	wantHeader(t, rep, "X-Remora-Served-By", "up-a/kp")
	wantHeader(t, rep, "X-Remora-Fallback", "true")

	eventually(t, 5*time.Second, "key two cooling", func() bool {
		k, ok := keyView(t, getProviderView(t, a, "keyed"), "two")
		return ok && k.State == "cooling" && k.CoolingUntil != ""
	})

	eventually(t, 5*time.Second, "keyed-pair served by keyed/kp via bearer one", func() bool {
		before := len(received(t, "keyed", control.RouteOpenAIChat))
		r := chat(t, chatBody("keyed-pair", false))
		if !served(r, "keyed/kp", false) {
			return false
		}
		after := received(t, "keyed", control.RouteOpenAIChat)[before:]
		return len(after) == 1 && bearerOf(after[0]) == upstreamKeyOne
	})

	var cooling struct {
		Items []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"items"`
	}
	decodeJSON(t, a.must(http.MethodGet, "/api/cooling", "", http.StatusOK), &cooling)
	for _, it := range cooling.Items {
		if it.Provider == "keyed" && it.Model == "kp" {
			t.Fatalf("GET /api/cooling contains keyed/kp: %+v", cooling.Items)
		}
	}

	// Clear the 429 script on two and verify two serves again once its 6s cooldown expires.
	fakesctl.Script(t, fakesURL(t, ""), "keyed", control.RouteOpenAIChat, control.Script{}, fakesctl.Key(upstreamKeyTwo))
	eventually(t, 15*time.Second, "key two serves again after cooldown", func() bool {
		before := len(received(t, "keyed", control.RouteOpenAIChat))
		r := chat(t, chatBody("keyed-pair", false))
		if !served(r, "keyed/kp", false) {
			return false
		}
		after := received(t, "keyed", control.RouteOpenAIChat)[before:]
		return len(after) == 1 && bearerOf(after[0]) == upstreamKeyTwo
	})
}
