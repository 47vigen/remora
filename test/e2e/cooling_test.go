//go:build e2e

package e2e

import (
	"net/http"
	"testing"
	"time"

	"github.com/47vigen/remora/test/fakes/control"
)

// coolChat sends a chat completion for the cool alias with the cool key.
func coolChat(t *testing.T) reply {
	t.Helper()
	return doV1(t, http.MethodPost, "/v1/chat/completions", keyCool, chatBody("cool", false))
}

// served reports whether rep is a 200 served by servedBy with x-remora-fallback set to fallback.
func served(rep reply, servedBy string, fallback bool) bool {
	want := "false"
	if fallback {
		want = "true"
	}
	return rep.Status == http.StatusOK &&
		rep.Header.Get("X-Remora-Served-By") == servedBy && rep.Header.Get("X-Remora-Fallback") == want
}

// awaitServed sends send every interval until an answer is a 200 served by servedBy without a fallback, and fails
// the test when none is by timeout. Cooling is applied by a poller, so a test sees its effect only eventually.
func awaitServed(t *testing.T, what string, send func() reply, servedBy string, interval, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		rep := send()
		if served(rep, servedBy, false) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not served by %s without fallback within %s; last status %d, served-by %q, fallback %q, body %s",
				what, servedBy, timeout, rep.Status, rep.Header.Get("X-Remora-Served-By"),
				rep.Header.Get("X-Remora-Fallback"), rep.Body)
		}
		time.Sleep(interval)
	}
}

// TestCoolingAndRecovery: a 402 with a retry hint cools its alias member, so later requests skip it without a
// fallback and never reach it; once the hint runs out and the upstream is healthy again, the member serves again.
func TestCoolingAndRecovery(t *testing.T) {
	resetFakes(t)
	script(t, "cool-a", control.RouteOpenAIChat, control.Script{
		Steps:  []control.Step{{Status: http.StatusPaymentRequired, Headers: map[string]string{"Retry-After": "4"}, Body: `{"error":{"message":"out of credit"}}`}},
		Repeat: true,
	})

	rep := coolChat(t)
	wantStatus(t, rep, http.StatusOK)
	wantHeader(t, rep, "X-Remora-Served-By", "cool-b/m1")
	wantHeader(t, rep, "X-Remora-Fallback", "true")

	// Eventually cool-a is out of the chain: cool-b answers first-hand, and cool-a sees no more traffic. If the
	// 4s cooldown ends in the middle of the check, cool-a is tried, answers 402 and cools again, so check again.
	deadline := time.Now().Add(10 * time.Second)
	for !served(coolChat(t), "cool-b/m1", false) || !quietAcross(t, 3) {
		if time.Now().After(deadline) {
			t.Fatalf("cool-a did not leave the chain within 10s")
		}
		time.Sleep(500 * time.Millisecond)
	}

	// The upstream recovers: back to the route's default 200. Once the cooldown ends, cool-a serves first again.
	script(t, "cool-a", control.RouteOpenAIChat, control.Script{Steps: []control.Step{}})
	awaitServed(t, "cool after recovery", func() reply { return coolChat(t) }, "cool-a/m1", 500*time.Millisecond, 15*time.Second)
}

const coolingEffectBudget = 3 * time.Second

// TestCoolingTakesEffectQuickly measures the time from a 402 failure on cool-a to the cooling decision appearing in
// /api/cooling (T0->T1) and to the cooled chain taking effect on /v1 without a fallback (T1->T2).
func TestCoolingTakesEffectQuickly(t *testing.T) {
	resetFakes(t)
	a := loginClient(t)
	// defer, not t.Cleanup: coolChat uses t.Context().
	defer func() {
		script(t, "cool-a", control.RouteOpenAIChat, control.Script{Steps: []control.Step{}})
		awaitServed(t, "cool after recovery", func() reply { return coolChat(t) }, "cool-a/m1", 500*time.Millisecond, 25*time.Second)
	}()

	script(t, "cool-a", control.RouteOpenAIChat, control.Script{
		Steps:  []control.Step{{Status: http.StatusPaymentRequired, Body: `{"error":{"message":"out of credit"}}`}},
		Repeat: true,
	})

	t0 := time.Now()
	rep := coolChat(t)
	wantStatus(t, rep, http.StatusOK)
	wantHeader(t, rep, "X-Remora-Served-By", "cool-b/m1")
	wantHeader(t, rep, "X-Remora-Fallback", "true")

	const pollCap = 15 * time.Second
	deadline := t0.Add(pollCap)
	for !hasCooling(coolingList(t, a), "cool-a", "m1") {
		if time.Now().After(deadline) {
			t.Fatalf("cool-a/m1 did not appear in /api/cooling within %s", pollCap)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t1 := time.Now()

	deadline = t1.Add(pollCap)
	for !served(coolChat(t), "cool-b/m1", false) {
		if time.Now().After(deadline) {
			t.Fatalf("cool-a/m1 was not skipped without fallback within %s after T1 (T0->T1=%s)", pollCap, t1.Sub(t0))
		}
		time.Sleep(100 * time.Millisecond)
	}
	t2 := time.Now()

	total := t2.Sub(t0)
	t.Logf("cooling timing: T0->T1=%s T1->T2=%s total=%s (budget=%s)", t1.Sub(t0), t2.Sub(t1), total, coolingEffectBudget)
	if total > coolingEffectBudget {
		t.Fatalf("cooling took %s (T0->T1=%s, T1->T2=%s), exceeds budget %s", total, t1.Sub(t0), t2.Sub(t1), coolingEffectBudget)
	}
}

// quietAcross sends n requests to the cool alias and reports whether every one was served by cool-b without a
// fallback while cool-a received nothing.
func quietAcross(t *testing.T, n int) bool {
	t.Helper()
	before := len(received(t, "cool-a", control.RouteOpenAIChat))
	for range n {
		rep := coolChat(t)
		wantStatus(t, rep, http.StatusOK)
		if !served(rep, "cool-b/m1", false) {
			return false
		}
	}
	return len(received(t, "cool-a", control.RouteOpenAIChat)) == before
}

// TestNoDroppedParamsHeaderForNonCodex: sampling parameters sent to a member that is not a Codex account reach it
// as they are, so no x-remora-dropped-params header is set.
func TestNoDroppedParamsHeaderForNonCodex(t *testing.T) {
	resetFakes(t)
	body := chatBody("fast", false)
	body["temperature"] = 0.2
	body["top_p"] = 0.9
	body["max_tokens"] = 64

	rep := chat(t, body)
	wantStatus(t, rep, http.StatusOK)
	wantHeader(t, rep, "X-Remora-Served-By", "up-a/m1")
	if v, ok := rep.Header["X-Remora-Dropped-Params"]; ok {
		t.Errorf("x-remora-dropped-params = %q, want no header", v)
	}
}

func TestCoolingOn5xx(t *testing.T) {
	resetFakes(t)
	script(t, "cool-a", control.RouteOpenAIChat, control.Script{
		Steps:  []control.Step{{Status: http.StatusServiceUnavailable, Body: `{"error":{"message":"unavailable"}}`}},
		Repeat: true,
	})
	rep := coolChat(t)
	wantStatus(t, rep, http.StatusOK)
	wantHeader(t, rep, "X-Remora-Served-By", "cool-b/m1")
	wantHeader(t, rep, "X-Remora-Fallback", "true")

	awaitServed(t, "cool after repeated 503s", func() reply { return coolChat(t) }, "cool-b/m1", 200*time.Millisecond, 20*time.Second)
	if !quietAcross(t, 3) {
		t.Fatal("cool-a still received traffic after opening its breaker")
	}
}
