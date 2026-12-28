package cooling

import (
	"context"
	"strings"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/engine/bifrost"
)

// Health is kept for aliases with an attempt timeout. A deadline saves the request that meets a slow member; health
// keeps the next ones from paying that wait. Unlike cooling it needs the successes too, and it takes a member out of
// those aliases only: for a caller without a deadline a slow answer is still an answer. Each deadline is judged on its
// own, because a member can be too slow for one alias and on time for another.
//
// shortcut: health is not persisted, so a restart lets a slow member take a few more attempts. Persist it with the
// cooldowns if that shows in practice.
const (
	healthAttempts = 20               // the newest attempts that count for one deadline
	healthWindow   = 10 * time.Minute // and how old they may be
	healthKept     = 200              // attempts kept per member, for all deadlines together
	healthMinimum  = 5                // fewer than this says nothing
	slowRetry      = time.Minute      // first wait before a slow member gets one request again; doubles on each miss
	maxSlowRetry   = 10 * time.Minute

	slowPrefix = "slow at "

	errAttemptTimeout = "ttft_timeout" // the front door's error code of an attempt that missed its deadline
)

// SlowReason is the Cooling.Reason of a member out of the chains of the aliases with this attempt timeout.
func SlowReason(limitSeconds int) string {
	return slowPrefix + (time.Duration(limitSeconds) * time.Second).String()
}

// IsSlow reports whether reason is a SlowReason.
func IsSlow(reason string) bool { return strings.HasPrefix(reason, slowPrefix) }

type attempt struct {
	at     time.Time
	ok     bool
	took   time.Duration // of an answer that was not streamed; 0 = unknown
	missed time.Duration // the deadline it missed; 0 = none
}

// onTime reports whether the attempt met limit. One cut off at a shorter deadline says nothing about it.
func (a attempt) onTime(limit time.Duration) (onTime, known bool) {
	return a.ok && a.took <= limit, a.missed == 0 || a.missed >= limit
}

// verdict is what one deadline makes of a member: out of the chains, or back in and counted afresh.
type verdict struct {
	out          bool
	since, until time.Time // when it went out or came back; when the next retry is due
	retry        time.Duration
}

type memberHealth struct {
	attempts []attempt
	verdicts map[time.Duration]*verdict // by deadline
}

func (c *Cooler) addAttemptLocked(t alias.Target, a attempt) *memberHealth {
	h := c.health[t]
	if h == nil {
		h = &memberHealth{verdicts: map[time.Duration]*verdict{}}
		c.health[t] = h
	}
	h.attempts = append(h.attempts, a)
	for len(h.attempts) > healthKept || c.now().Sub(h.attempts[0].at) > healthWindow && len(h.attempts) > 1 {
		h.attempts = h.attempts[1:]
	}
	return h
}

// share counts the newest attempts that say something about limit, and those on time.
func (h *memberHealth) share(limit time.Duration, since, now time.Time) (onTime, n int) {
	for i := len(h.attempts) - 1; i >= 0 && n < healthAttempts; i-- {
		a := h.attempts[i]
		good, known := a.onTime(limit)
		if !known || a.at.Before(since) || now.Sub(a.at) > healthWindow {
			continue
		}
		n++
		if good {
			onTime++
		}
	}
	return onTime, n
}

// recordAnswer counts a successful row. A stream's latency covers the whole stream, so a stream that ended well counts
// as on time.
func (c *Cooler) recordAnswer(ctx context.Context, row bifrost.Log) error {
	t, ok := memberOf(row)
	if !ok {
		return nil
	}
	a := attempt{at: row.Timestamp, ok: true}
	if !row.Stream && row.Latency != nil {
		a.took = time.Duration(*row.Latency * float64(time.Millisecond))
	}
	c.mu.Lock()
	for limit, v := range c.addAttemptLocked(t, a).verdicts {
		if onTime, _ := a.onTime(limit); v.out && onTime && !a.at.Before(v.since) {
			c.restoreLocked(ctx, t, limit, v)
		}
	}
	c.mu.Unlock()
	return c.flush(ctx)
}

func (c *Cooler) restoreLocked(ctx context.Context, t alias.Target, limit time.Duration, v *verdict) {
	*v = verdict{since: c.now()}
	c.changedLocked()
	c.log.InfoContext(ctx, "slow alias member restored", "provider", t.Provider, "model", t.Model, "limit", limit)
}

// recordFailure counts a failed row; missed is the deadline it was cut off at, or 0. Only a missed deadline can take a
// member out, so an alias without an attempt timeout never causes it.
func (c *Cooler) recordFailure(ctx context.Context, row bifrost.Log, missed time.Duration) error {
	t, ok := memberOf(row)
	if !ok {
		return nil
	}
	now := c.now()
	c.mu.Lock()
	h := c.addAttemptLocked(t, attempt{at: row.Timestamp, missed: missed})
	if missed > 0 {
		v := h.verdicts[missed]
		if v == nil {
			v = &verdict{}
			h.verdicts[missed] = v
		}
		if v.out {
			if !row.Timestamp.Before(v.since) {
				v.retry = min(v.retry*2, maxSlowRetry)
				v.until = now.Add(v.retry)
			}
		} else if onTime, n := h.share(missed, v.since, now); n >= healthMinimum && onTime*2 < n {
			*v = verdict{out: true, since: now, until: now.Add(slowRetry), retry: slowRetry}
			c.changedLocked()
			c.log.InfoContext(ctx, "alias member slow", "provider", t.Provider, "model", t.Model, "limit", missed,
				"on_time", onTime, "attempts", n)
		}
	}
	c.mu.Unlock()
	return c.flush(ctx)
}

// missedDeadline reads the deadline from the front door's error message, "<what happened> of <duration>".
func missedDeadline(message string) time.Duration {
	_, last, _ := strings.Cut(message, " deadline of ")
	d, _ := time.ParseDuration(last)
	return d
}

// expireSlowLocked puts back a member whose retry nobody carried for long after it was due: only HTTP requests carry
// one, and the alias may be quiet or gone.
func (c *Cooler) expireSlowLocked(ctx context.Context, now time.Time) {
	for t, h := range c.health {
		for limit, v := range h.verdicts {
			if v.out && now.Sub(v.until) >= maxSlowRetry {
				c.restoreLocked(ctx, t, limit, v)
			}
		}
	}
}

func (c *Cooler) slowLocked(t alias.Target, limitSeconds int) *verdict {
	if h := c.health[t]; h != nil {
		if v := h.verdicts[time.Duration(limitSeconds)*time.Second]; v != nil && v.out {
			return v
		}
	}
	return nil
}

// SplitSlow divides the chain of an alias with this attempt timeout into its live and its slow members. When every
// member is slow, all of them stay live.
func (c *Cooler) SplitSlow(chain []alias.Target, limitSeconds int) (live, slow []alias.Target) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range chain {
		if c.slowLocked(t, limitSeconds) != nil {
			slow = append(slow, t)
		} else {
			live = append(live, t)
		}
	}
	if len(live) == 0 {
		return chain, nil
	}
	return live, slow
}

// RetrySlow returns the first slow member of the chain that is due for one more request, and books its next turn.
// The request keeps the alias's deadline and its live members as fallbacks, and its log row decides the member.
func (c *Cooler) RetrySlow(chain []alias.Target, limitSeconds int) (alias.Target, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for _, t := range chain {
		if v := c.slowLocked(t, limitSeconds); v != nil && !now.Before(v.until) {
			v.until = now.Add(v.retry)
			return t, true
		}
	}
	return alias.Target{}, false
}
