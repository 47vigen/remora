package cooling

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/47vigen/remora/internal/engine/bifrost"
)

const (
	disabledReason401 = "401 credential rejected"
	failureRingHours  = 24
)

// KeyBook reads and disables provider keys for per-key failure handling. *store.Store satisfies it.
type KeyBook interface {
	LiveProviderKeys(ctx context.Context, provider string) ([]string, error)
	DisableProviderKey(ctx context.Context, id, reason string) error
}

// KeyCooling is one provider key temporarily kept out of rotation.
type KeyCooling struct {
	KeyID  string
	Until  time.Time
	Reason string
}

type hourBucket struct {
	hour  int64
	count int
	last  time.Time
}

type keyFailureRing struct {
	buckets [failureRingHours]hourBucket
}

func hourOf(t time.Time) int64 {
	return t.UTC().Truncate(time.Hour).Unix() / 3600
}

// KeyLive reports whether provider key id is not currently cooling.
func (c *Cooler) KeyLive(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, cooling := c.keyCooling[id]
	return !cooling
}

// KeySnapshot lists the cooling provider keys, sorted by key ID.
func (c *Cooler) KeySnapshot() []KeyCooling {
	c.mu.Lock()
	out := make([]KeyCooling, 0, len(c.keyCooling))
	for _, s := range c.keyCooling {
		out = append(out, s)
	}
	c.mu.Unlock()
	slices.SortFunc(out, func(x, y KeyCooling) int {
		return cmp.Compare(x.KeyID, y.KeyID)
	})
	return out
}

// EndKeyCooling ends any active cooldown on key id, records the reset time so stale in-flight
// failures from before the recovery/secret rotation cannot re-disable it, and reconciles when state changed.
func (c *Cooler) EndKeyCooling(ctx context.Context, id string) error {
	c.mu.Lock()
	c.keyResetAt[id] = c.now()
	if _, ok := c.keyCooling[id]; ok {
		delete(c.keyCooling, id)
		delete(c.keyHits, id)
		c.changedLocked()
		c.log.InfoContext(ctx, "provider key restored", "key_id", id)
	}
	c.mu.Unlock()
	return c.flush(ctx)
}

// KeyFailures returns the failed attempt count for key id in the last 24 hours and the timestamp of the newest one.
func (c *Cooler) KeyFailures(id string, now time.Time) (n int, last time.Time) {
	if now.IsZero() {
		now = c.now()
	}
	nowHour := hourOf(now)
	minHour := nowHour - (failureRingHours - 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	ring := c.keyFailures[id]
	if ring == nil {
		return 0, time.Time{}
	}
	for _, b := range ring.buckets {
		if b.count > 0 && b.hour >= minHour && b.hour <= nowHour {
			n += b.count
			if b.last.After(last) {
				last = b.last
			}
		}
	}
	return n, last
}

// observeAttempts processes a row's attempt trail before the member path runs. It reports true when row is an error
// whose final attempt was absorbed by per-key handling so the member path must be skipped.
func (c *Cooler) observeAttempts(ctx context.Context, row bifrost.Log) (absorbed bool) {
	if c.cfg.Keys == nil || len(row.AttemptTrail) == 0 || row.Provider == "" {
		return false
	}
	provider := bifrost.PublicProvider(row.Provider)
	liveIDs, err := c.cfg.Keys.LiveProviderKeys(ctx, provider)
	if err != nil {
		if ctx.Err() == nil {
			c.log.WarnContext(ctx, "cooling: read provider keys", "provider", provider, "err", err)
		}
		return false
	}
	if len(liveIDs) == 0 {
		return false
	}
	liveSet := make(map[string]bool, len(liveIDs))
	for _, id := range liveIDs {
		liveSet[id] = true
	}

	at := row.Timestamp
	if at.IsZero() {
		at = c.now()
	}
	var lastHandled bool
	lastIdx := len(row.AttemptTrail) - 1
	for i, rec := range row.AttemptTrail {
		if rec.FailureClass == "" || !liveSet[rec.KeyID] {
			continue
		}
		c.mu.Lock()
		c.recordKeyFailureLocked(rec.KeyID, at)
		resetAt := c.keyResetAt[rec.KeyID]
		c.mu.Unlock()
		if !resetAt.IsZero() && !at.After(resetAt) {
			continue
		}

		code := 0
		if rec.StatusCode != nil {
			code = *rec.StatusCode
		}
		var handled bool
		switch {
		case code == http.StatusUnauthorized:
			if err := c.cfg.Keys.DisableProviderKey(ctx, rec.KeyID, disabledReason401); err != nil {
				if ctx.Err() == nil {
					c.log.WarnContext(ctx, "cooling: disable provider key", "provider", provider, "key_id", rec.KeyID, "err", err)
				}
				continue
			}
			delete(liveSet, rec.KeyID)
			c.mu.Lock()
			delete(c.keyCooling, rec.KeyID)
			delete(c.keyHits, rec.KeyID)
			c.changedLocked()
			c.log.InfoContext(ctx, "provider key disabled", "provider", provider, "key_id", rec.KeyID, "reason", disabledReason401)
			c.mu.Unlock()
			handled = true

		case rec.FailureClass == "quota" || rec.FailureClass == "credential":
			c.mu.Lock()
			if c.hasOtherLiveKeyLocked(liveSet, rec.KeyID) {
				d := c.cfg.Default
				if rec.RetryAfterMS > 0 {
					d = min(time.Duration(rec.RetryAfterMS)*time.Millisecond, maxCooldown)
				}
				reason := rec.FailureClass
				if code > 0 {
					reason = strconv.Itoa(code)
				}
				c.coolKeyLocked(rec.KeyID, provider, d, reason)
				handled = true
			}
			c.mu.Unlock()

		case code == http.StatusTooManyRequests:
			c.mu.Lock()
			if c.hasOtherLiveKeyLocked(liveSet, rec.KeyID) {
				if rec.RetryAfterMS > 0 {
					d := min(time.Duration(rec.RetryAfterMS)*time.Millisecond, maxCooldown)
					c.coolKeyLocked(rec.KeyID, provider, d, strconv.Itoa(code))
				} else if countHit(c.keyHits, rec.KeyID, at, c.cfg.Threshold, c.cfg.Window) {
					c.coolKeyLocked(rec.KeyID, provider, c.cfg.Default, strconv.Itoa(code))
				}
				handled = true
			}
			c.mu.Unlock()
		}
		if i == lastIdx {
			lastHandled = handled
		}
	}

	if err := c.flush(ctx); err != nil && ctx.Err() == nil {
		c.log.WarnContext(ctx, "cooling: apply key state", "err", err)
	}
	return row.Status == "error" && lastHandled
}

func (c *Cooler) recordKeyFailureLocked(id string, at time.Time) {
	ring := c.keyFailures[id]
	if ring == nil {
		ring = &keyFailureRing{}
		c.keyFailures[id] = ring
	}
	h := hourOf(at)
	idx := ((h % failureRingHours) + failureRingHours) % failureRingHours
	b := &ring.buckets[idx]
	if b.hour != h {
		*b = hourBucket{hour: h}
	}
	b.count++
	if at.After(b.last) {
		b.last = at
	}
}

func (c *Cooler) hasOtherLiveKeyLocked(liveSet map[string]bool, id string) bool {
	for other := range liveSet {
		if other == id {
			continue
		}
		if _, cooling := c.keyCooling[other]; !cooling {
			return true
		}
	}
	return false
}

func (c *Cooler) coolKeyLocked(id, provider string, d time.Duration, reason string) {
	until := c.now().Add(d)
	cur, cooling := c.keyCooling[id]
	if cooling && !until.After(cur.Until) {
		return
	}
	c.keyCooling[id] = KeyCooling{KeyID: id, Until: until, Reason: reason}
	if cooling {
		return // a later deadline changes no engine state
	}
	c.changedLocked()
	c.log.Info("provider key cooling", "provider", provider, "key_id", id, "reason", reason, "until", until)
}

// shortcut: key cooldowns are not persisted; a restart lets a cooled key take one more 429 before it cools again.
// Persist in the cooling table if soak shows that hurts.
func (c *Cooler) expireKeysLocked(ctx context.Context, now time.Time) {
	for id, s := range c.keyCooling {
		if !now.Before(s.Until) {
			delete(c.keyCooling, id)
			delete(c.keyHits, id)
			c.changedLocked()
			c.log.InfoContext(ctx, "provider key restored", "key_id", id)
		}
	}
}
