package proxy

import (
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/47vigen/remora/internal/alias"
)

type pickChain struct {
	alias.Chain
	cursor *atomic.Uint64 // round-robin; kept across SetChains for the same alias
}

// Picker picks the member a spreading or cost alias's request tries first, from the live chains the reconciler
// publishes, the starts of the last minute, and sticky cost sessions. It is safe for concurrent use.
type Picker struct {
	chains  atomic.Pointer[map[string]pickChain]
	members atomic.Pointer[map[string]bool] // load keys of every published member; only these are counted
	recent  *recentStarts
	cost    *costSessions
	intn    func(n int) int
}

// NewPicker returns a Picker; nil now and intn mean time.Now and rand.IntN.
func NewPicker(now func() time.Time, intn func(n int) int) *Picker {
	if intn == nil {
		intn = rand.IntN
	}
	return &Picker{recent: newRecentStarts(now), cost: newCostSessions(now), intn: intn}
}

// SetChains replaces every published chain; the reconciler calls it after each committed pass.
func (p *Picker) SetChains(chains map[string]alias.Chain) {
	old := p.chains.Load()
	next := make(map[string]pickChain, len(chains))
	for name, c := range chains {
		pc := pickChain{Chain: c, cursor: new(atomic.Uint64)}
		if old != nil {
			if prev, ok := (*old)[name]; ok {
				pc.cursor = prev.cursor
			}
		}
		next[name] = pc
	}
	members := map[string]bool{}
	for _, c := range chains {
		for _, m := range c.Members {
			members[loadKey(m)] = true
		}
	}
	p.chains.Store(&next)
	p.members.Store(&members)
}

// Pick returns the member ref to send as X-Remora-First for aliasName, or "" when it has no published chain.
// session is the conversation affinity key ("" disables stickiness for cost aliases; other strategies ignore it).
// Ties go to the lower index (declared order).
func (p *Picker) Pick(aliasName, session string) string {
	m := p.chains.Load()
	if m == nil {
		return ""
	}
	c, ok := (*m)[aliasName]
	if !ok || len(c.Members) == 0 {
		return ""
	}
	n := len(c.Members)
	switch c.Strategy {
	case alias.StrategyRoundRobin:
		return c.Members[(c.cursor.Add(1)-1)%uint64(n)]
	case alias.StrategyRandom:
		return c.Members[p.intn(n)]
	case alias.StrategyP2C:
		if n == 1 {
			return c.Members[0]
		}
		i, j := p.intn(n), p.intn(n)
		for j == i {
			j = p.intn(n)
		}
		i, j = min(i, j), max(i, j)
		if p.recent.Count(loadKey(c.Members[j])) < p.recent.Count(loadKey(c.Members[i])) {
			return c.Members[j]
		}
		return c.Members[i]
	case alias.StrategyLeastUsed:
		best, bestN := 0, p.recent.Count(loadKey(c.Members[0]))
		for i := 1; i < n; i++ {
			if k := p.recent.Count(loadKey(c.Members[i])); k < bestN {
				best, bestN = i, k
			}
		}
		return c.Members[best]
	case alias.StrategyCost:
		return p.cost.pick(aliasName, session, c.Chain)
	}
	return ""
}

// Started records a start against the member that served the request (x-remora-served-by), so a fallback counts
// where it landed. "" is ignored.
func (p *Picker) Started(servedBy string) {
	// Only published members are counted, so arbitrary model names a client sends cannot grow the counters.
	if m := p.members.Load(); servedBy != "" && m != nil && (*m)[loadKey(servedBy)] {
		p.recent.Add(loadKey(servedBy))
	}
}

func (p *Picker) starts(ref string) int { return p.recent.Count(loadKey(ref)) }

// loadKey drops a thinking suffix, so a member and the served-by value that names it count as one upstream model.
func loadKey(ref string) string {
	if base, _, ok := alias.ParseThinking(ref); ok {
		return base
	}
	return ref
}
