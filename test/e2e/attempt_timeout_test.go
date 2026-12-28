//go:build e2e

package e2e

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/47vigen/remora/test/fakes/control"
)

// TestAttemptTimeout: a member that accepts a request and stays silent hands it to the next member at the alias's
// deadline, streamed or not. After a few such attempts it leaves that alias's chain, and no other alias's.
func TestAttemptTimeout(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)
	script(t, "slow-a", control.RouteOpenAIChat, control.Script{Steps: []control.Step{{DelayMS: 20_000}}, Repeat: true})
	defer script(t, "slow-a", control.RouteOpenAIChat, control.Script{Steps: []control.Step{}})

	for i := range 6 {
		start := time.Now()
		rep := doV1(t, http.MethodPost, "/v1/chat/completions", keyFull, chatBody("timed", i%2 == 1))
		wantStatus(t, rep, http.StatusOK)
		wantHeader(t, rep, "X-Remora-Served-By", "slow-b/m1")
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("request %d took %s, want the next member after 1s", i, d)
		}
	}
	awaitServed(t, "timed without the slow member",
		func() reply {
			return doV1(t, http.MethodPost, "/v1/chat/completions", keyFull, chatBody("timed", false))
		},
		"slow-b/m1", 200*time.Millisecond, 15*time.Second)

	type member struct {
		Provider, Reason string
		Aliases          []string
	}
	var list struct{ Items []member }
	decodeJSON(t, a.must(http.MethodGet, "/api/cooling", "", http.StatusOK), &list)
	i := slices.IndexFunc(list.Items, func(c member) bool { return c.Provider == "slow-a" })
	if i < 0 || list.Items[i].Reason != "slow at 1s" || !slices.Equal(list.Items[i].Aliases, []string{"timed"}) {
		t.Fatalf("cooling = %+v, want slow-a slow for timed only", list.Items)
	}

	// Without a deadline the same member is still asked first, and its late answer is an answer.
	script(t, "slow-a", control.RouteOpenAIChat, control.Script{Steps: []control.Step{{DelayMS: 2_000, Body: slowAnswer}}, Repeat: true})
	rep := doV1(t, http.MethodPost, "/v1/chat/completions", keyFull, chatBody("untimed", false))
	wantStatus(t, rep, http.StatusOK)
	wantHeader(t, rep, "X-Remora-Served-By", "slow-a/m1")
}

const slowAnswer = `{"id":"c1","object":"chat.completion","created":1,"model":"m1","choices":[{"index":0,` +
	`"message":{"role":"assistant","content":"late"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
