package cooling

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/engine/cliproxyapi"
)

// DefaultTick is how often Run puts back members whose cooldown ended, when Run is given no tick.
const DefaultTick = 5 * time.Second

// ErrFeedClosed means the log feed Run reads was closed, for example because the feed dropped a subscriber that
// fell behind. The caller subscribes again and calls Run again.
var ErrFeedClosed = errors.New("cooling: log feed closed")

// EventFrom turns a front-door log row, with its error details, into an Event. It reports false unless the row is an
// upstream error: 404 minimum_discount_not_met, 402, 429, or 5xx (including request_timed_out/504 and
// provider_connection_failed/502).
// The front door records Retry-After separately from the error body, including for timed 503s and OAuth pool 429s.
func EventFrom(l bifrost.Log) (Event, bool) {
	if l.Status != "error" || l.Provider == "" || l.Model == "" {
		return Event{}, false
	}
	code, retryAfter := l.Failure()
	errCode := l.FailureCode()
	if !keepEvent(code, errCode) {
		return Event{}, false
	}
	target, ok := memberOf(l)
	if !ok {
		return Event{}, false
	}
	return Event{
		ID: l.ID, At: l.Timestamp, Target: target,
		StatusCode: code, ErrorCode: errCode, RetryAfter: retryAfter, Subscription: l.Provider == bifrost.OAuthProvider,
	}, true
}

// memberOf is the member a row was sent to, in user names.
func memberOf(l bifrost.Log) (alias.Target, bool) {
	provider, model, ok := strings.Cut(cliproxyapi.UserRef(l.Provider, l.Model), "/")
	if !ok || provider == "" || model == "" {
		return alias.Target{}, false
	}
	if l.Provider == bifrost.OAuthProvider && !cliproxyapi.IsSubscription(provider) {
		return alias.Target{}, false
	}
	return alias.Target{Provider: provider, Model: model}, true
}

func keepEvent(statusCode int, errCode string) bool {
	if statusCode == http.StatusNotFound && errCode == errMinimumDiscountNotMet {
		return true
	}
	return statusCode == http.StatusPaymentRequired || statusCode == http.StatusTooManyRequests || transient(statusCode)
}

// RetryAfter parses a probe response's Retry-After, as delta-seconds or an HTTP date.
func RetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(min(seconds, uint64(maxCooldown/time.Second))) * time.Second
	}
	if deadline, err := http.ParseTime(value); err == nil {
		return min(maxCooldown, max(0, deadline.Sub(now)))
	}
	return 0
}

// Run follows the shared log feed until ctx is done or rows is closed. Every successful row counts for the member's
// health. It fetches details for error rows and for rotated rows (NumberOfRetries > 0 when key routing is enabled); a
// failed fetch is logged and the row skipped. Every tick (DefaultTick when tick ≤ 0) it puts back members and keys whose cooldown ended.
//
// Rows that started before Run did are skipped: the feed replays its recent past when it starts, and a failure from
// before a restart already had its cooldown, so it must not start a new full one. Call Run before /v1 opens.
func (c *Cooler) Run(ctx context.Context, rows <-chan bifrost.Log, detail func(context.Context, string) (bifrost.Log, error), tick time.Duration) error {
	if tick <= 0 {
		tick = DefaultTick
	}
	since := c.now()
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := c.Expire(ctx); err != nil && ctx.Err() == nil {
				c.log.WarnContext(ctx, "cooling: restore members", "err", err)
			}
		case row, ok := <-rows:
			if !ok {
				return ErrFeedClosed
			}
			c.handle(ctx, row, detail, since)
		}
	}
}

// handle observes one row of the feed.
func (c *Cooler) handle(ctx context.Context, row bifrost.Log, detail func(context.Context, string) (bifrost.Log, error), since time.Time) {
	c.handleWith(ctx, row, detail, since, c.Observe)
}

func (c *Cooler) handleWith(
	ctx context.Context,
	row bifrost.Log,
	detail func(context.Context, string) (bifrost.Log, error),
	since time.Time,
	observe func(context.Context, Event) error,
) {
	if row.Timestamp.Before(since) {
		return
	}
	if row.Status == "success" {
		if err := c.recordAnswer(ctx, row); err != nil && ctx.Err() == nil {
			c.log.WarnContext(ctx, "cooling: record answer", "err", err)
		}
	}
	wantDetail := row.Status == "error" || (c.cfg.Keys != nil && row.Status != "processing" && row.NumberOfRetries > 0)
	if !wantDetail {
		return
	}
	seen := c.now()
	full, err := detail(ctx, row.ID)
	detailDur := c.now().Sub(seen)
	if err != nil {
		if ctx.Err() == nil {
			c.log.WarnContext(ctx, "cooling: read log row", "id", row.ID, "err", err)
		}
		return
	}
	// The list row is authoritative for what the detail may leave empty.
	if full.ID == "" {
		full.ID = row.ID
	}
	if full.Timestamp.IsZero() {
		full.Timestamp = row.Timestamp
	}
	if full.Latency == nil {
		full.Latency = row.Latency
	}
	if full.Provider == "" {
		full.Provider = row.Provider
	}
	if full.Model == "" {
		full.Model = row.Model
	}
	if full.Status == "" {
		full.Status = row.Status
	}
	if full.NumberOfRetries == 0 {
		full.NumberOfRetries = row.NumberOfRetries
	}
	if c.observeAttempts(ctx, full) {
		return
	}
	e, ok := EventFrom(full)
	if !ok {
		return
	}
	e.Seen = seen
	if !full.Timestamp.IsZero() {
		e.EndedAt = full.Timestamp
		if full.Latency != nil && *full.Latency > 0 {
			e.EndedAt = e.EndedAt.Add(time.Duration(*full.Latency * float64(time.Millisecond)))
		}
	}
	e.DetailDur = detailDur
	if missed := e.ErrorCode == errAttemptTimeout; missed || transient(e.StatusCode) {
		var deadline time.Duration
		if missed {
			deadline = missedDeadline(full.FailureMessage())
		}
		if err := c.recordFailure(ctx, full, deadline); err != nil && ctx.Err() == nil {
			c.log.WarnContext(ctx, "cooling: record failure", "err", err)
		}
		if missed {
			return // the share of on-time answers decides, not the breaker's count of failures
		}
	}
	if err := observe(ctx, e); err != nil && ctx.Err() == nil {
		c.log.WarnContext(ctx, "cooling: observe failure", "err", err)
	}
}
