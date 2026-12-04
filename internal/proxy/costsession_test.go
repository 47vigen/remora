package proxy

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
)

func costChain(members []string, prices []int64) map[string]alias.Chain {
	return map[string]alias.Chain{
		"c": {Strategy: alias.StrategyCost, Members: members, Prices: prices},
	}
}

func TestPickCostCheapestForNewSession(t *testing.T) {
	p := NewPicker(nil, nil)
	p.SetChains(costChain([]string{"b", "a", "c"}, []int64{100, 200, -1}))

	if got := p.Pick("c", ""); got != "b" {
		t.Fatalf("Pick(empty session) = %q, want b", got)
	}
	if n := len(p.cost.entries); n != 0 {
		t.Fatalf("empty session stored %d entries, want 0", n)
	}
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("Pick(s1) = %q, want b", got)
	}
	if n := len(p.cost.entries); n != 1 {
		t.Fatalf("entries after s1 = %d, want 1", n)
	}
}

func TestPickCostSticky(t *testing.T) {
	p := NewPicker(nil, nil)
	p.SetChains(costChain([]string{"b", "a"}, []int64{100, 120}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("initial pick = %q, want b", got)
	}

	// a becomes cheaper (95 vs 100 = 5% cheaper < 10% threshold) -> s1 stays on b.
	p.SetChains(costChain([]string{"a", "b"}, []int64{95, 100}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("sticky pick at 5%% cheaper = %q, want b", got)
	}
	// A brand new session gets the cheapest (a).
	if got := p.Pick("c", "s2"); got != "a" {
		t.Fatalf("new session s2 = %q, want a", got)
	}
}

func TestPickCostMargin(t *testing.T) {
	// Sticky b at 100: a at 91 (9%) and 901/1000 (9.9%) keep b; a at 90 (exact 10%) switches to a.
	p := NewPicker(nil, nil)
	p.SetChains(costChain([]string{"b", "a"}, []int64{100, 110}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("initial = %q, want b", got)
	}

	p.SetChains(costChain([]string{"a", "b"}, []int64{91, 100}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("at 91 vs 100 (9%%) = %q, want b", got)
	}

	// Fine-grained 9.9% check: 901 vs 1000 must stay sticky.
	p.SetChains(costChain([]string{"a", "b"}, []int64{901, 1000}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("at 901 vs 1000 (9.9%%) = %q, want b", got)
	}

	// Exact 10%: 90 vs 100 switches.
	p.SetChains(costChain([]string{"a", "b"}, []int64{90, 100}))
	if got := p.Pick("c", "s1"); got != "a" {
		t.Fatalf("at 90 vs 100 (exact 10%%) = %q, want a", got)
	}

	// Exact 10% at finer scale: 900 vs 1000 switches back from a to b.
	p.SetChains(costChain([]string{"b", "a"}, []int64{900, 1000}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("at 900 vs 1000 (exact 10%%) = %q, want b", got)
	}
}

func TestPickCostUnpricedSticky(t *testing.T) {
	p := NewPicker(nil, nil)
	// Initially unpriced -> s1 binds to c (-1).
	p.SetChains(costChain([]string{"c", "a"}, []int64{-1, -1}))
	if got := p.Pick("c", "s1"); got != "c" {
		t.Fatalf("initial = %q, want c", got)
	}

	// Market arrives: a is priced (50), c remains unpriced (-1) -> switches to a.
	p.SetChains(costChain([]string{"a", "c"}, []int64{50, -1}))
	if got := p.Pick("c", "s1"); got != "a" {
		t.Fatalf("unpriced sticky vs priced = %q, want a", got)
	}
}

func TestPickCostMemberGone(t *testing.T) {
	p := NewPicker(nil, nil)
	p.SetChains(costChain([]string{"b", "a", "c"}, []int64{100, 110, 120}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("initial = %q, want b", got)
	}

	// b leaves the chain (cooled or dropped) -> switches to Members[0] (a).
	p.SetChains(costChain([]string{"a", "c"}, []int64{110, 120}))
	if got := p.Pick("c", "s1"); got != "a" {
		t.Fatalf("after b gone = %q, want a", got)
	}
}

func TestPickCostBindsToPick(t *testing.T) {
	p := NewPicker(nil, nil)
	p.SetChains(costChain([]string{"b/x", "a/x"}, []int64{100, 110}))
	if got := p.Pick("c", "s1"); got != "b/x" {
		t.Fatalf("initial = %q, want b/x", got)
	}

	// Fallback a/x actually served the response; session must remain bound to b/x.
	p.Started("a/x")
	p.SetChains(costChain([]string{"a/x", "b/x"}, []int64{95, 100}))
	if got := p.Pick("c", "s1"); got != "b/x" {
		t.Fatalf("after Started(a/x) = %q, want b/x", got)
	}
}

func TestPickCostIdleExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	p := NewPicker(func() time.Time { return now }, nil)
	p.SetChains(costChain([]string{"b", "a"}, []int64{100, 110}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("initial = %q, want b", got)
	}

	// 59 minutes later: still sticky even if a is 5% cheaper.
	now = now.Add(59 * time.Minute)
	p.SetChains(costChain([]string{"a", "b"}, []int64{95, 100}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("at +59m = %q, want b", got)
	}

	// 61 minutes after last use: expired -> treated as new session (cheapest a).
	now = now.Add(61 * time.Minute)
	if got := p.Pick("c", "s1"); got != "a" {
		t.Fatalf("at +61m idle = %q, want a", got)
	}
}

func TestPickCostMapBounded(t *testing.T) {
	p := NewPicker(nil, nil)
	p.cost.cap = 2
	p.SetChains(costChain([]string{"b", "a"}, []int64{100, 110}))

	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("s1 = %q, want b", got)
	}
	if got := p.Pick("c", "s2"); got != "b" {
		t.Fatalf("s2 = %q, want b", got)
	}
	if got := p.Pick("c", "s3"); got != "b" {
		t.Fatalf("s3 = %q, want b", got)
	}
	if n := len(p.cost.entries); n != 2 {
		t.Fatalf("len(entries) = %d, want 2", n)
	}

	// When a becomes 5% cheaper, s1 and s2 stay sticky on b, while unrecorded s3 gets a.
	p.SetChains(costChain([]string{"a", "b"}, []int64{95, 100}))
	if got := p.Pick("c", "s1"); got != "b" {
		t.Fatalf("s1 after reorder = %q, want b", got)
	}
	if got := p.Pick("c", "s2"); got != "b" {
		t.Fatalf("s2 after reorder = %q, want b", got)
	}
	if got := p.Pick("c", "s3"); got != "a" {
		t.Fatalf("s3 (unrecorded) after reorder = %q, want a", got)
	}
	if n := len(p.cost.entries); n != 2 {
		t.Fatalf("len(entries) after s3 = %d, want 2", n)
	}
}

func TestPickCostConcurrent(t *testing.T) {
	p := NewPicker(nil, nil)
	c1 := costChain([]string{"a", "b", "c", "d"}, []int64{100, 110, 120, -1})
	c2 := costChain([]string{"b", "a", "c", "d"}, []int64{70, 100, 120, -1})
	p.SetChains(c1)

	sessions := make([]string, 100)
	for i := range sessions {
		sessions[i] = fmt.Sprintf("sess-%d", i)
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 1000 {
				got := p.Pick("c", sessions[(g*31+i)%len(sessions)])
				if got != "a" && got != "b" && got != "c" && got != "d" {
					t.Errorf("unexpected pick %q", got)
					return
				}
			}
		})
	}
	wg.Go(func() {
		for i := range 20 {
			if i%2 == 0 {
				p.SetChains(c2)
			} else {
				p.SetChains(c1)
			}
		}
	})
	wg.Wait()
}
