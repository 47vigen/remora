package proxy

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/47vigen/remora/internal/alias"
)

const (
	costSessionTTL = time.Hour
	costSessionCap = 65536
	costSweepEvery = time.Minute
)

type sessKey struct {
	alias   string
	session string
}

type costEntry struct {
	ref string
	at  int64 // unix nanoseconds of last use
}

// costSessions holds per-(alias, session) sticky picks for StrategyCost.
// It is safe for concurrent use.
type costSessions struct {
	mu        sync.Mutex
	now       func() time.Time
	cap       int // defaults to costSessionCap; tests may override
	lastSweep atomic.Int64
	entries   map[sessKey]costEntry
}

func newCostSessions(now func() time.Time) *costSessions {
	if now == nil {
		now = time.Now
	}
	cs := &costSessions{
		now:     now,
		cap:     costSessionCap,
		entries: make(map[sessKey]costEntry),
	}
	cs.lastSweep.Store(now().UnixNano())
	return cs
}

func (cs *costSessions) pick(aliasName, session string, c alias.Chain) string {
	if session == "" {
		return c.Members[0]
	}
	now := cs.now().UnixNano()
	sweep := false
	if last := cs.lastSweep.Load(); now-last >= int64(costSweepEvery) {
		sweep = cs.lastSweep.CompareAndSwap(last, now)
	}

	k := sessKey{alias: aliasName, session: session}
	cs.mu.Lock()
	defer cs.mu.Unlock()

	if sweep {
		cutoff := now - int64(costSessionTTL)
		for ek, ev := range cs.entries {
			if ev.at < cutoff {
				delete(cs.entries, ek)
			}
		}
	}

	e, ok := cs.entries[k]
	if ok && now-e.at > int64(costSessionTTL) {
		delete(cs.entries, k)
		ok = false
	}

	chosen := c.Members[0]
	if ok {
		if idx := slices.Index(c.Members, e.ref); idx >= 0 {
			p0 := memberPrice(c.Prices, 0)
			pi := memberPrice(c.Prices, idx)
			// Stay sticky unless Members[0] is priced and either sticky is unpriced or Members[0] is at least 10 % cheaper.
			if p0 < 0 || (pi >= 0 && p0*10 > pi*9) {
				chosen = e.ref
			}
		}
	}

	if ok || len(cs.entries) < cs.cap {
		cs.entries[k] = costEntry{ref: chosen, at: now}
	}
	return chosen
}

func memberPrice(prices []int64, idx int) int64 {
	if idx < len(prices) {
		return prices[idx]
	}
	return -1
}
