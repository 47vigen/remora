package surplus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// Run drains pending charge lookup jobs through a 4/s rate limiter until ctx is cancelled.
func (c *Charges) Run(ctx context.Context) {
	limiter := rate.NewLimiter(rate.Every(c.rateInterval), 1)
	var (
		next    *lookupJob
		retries []lookupJob
	)
	for {
		if next == nil {
			select {
			case job := <-c.queue:
				next = &job
			default:
			}
		}
		if next == nil && len(retries) == 0 {
			select {
			case <-ctx.Done():
				return
			case job := <-c.queue:
				next = &job
			}
		}

		// Pick the earliest readyAt among the peeked queue head and the earliest pending retry.
		fromRetry := false
		var target lookupJob
		switch {
		case next == nil:
			fromRetry = true
			target = retries[0]
		case len(retries) == 0:
			target = *next
		case retries[0].readyAt.Before(next.readyAt):
			fromRetry = true
			target = retries[0]
		default:
			target = *next
		}

		if wait := target.readyAt.Sub(c.now()); wait > 0 {
			timer := time.NewTimer(wait)
			if fromRetry && next == nil {
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case job := <-c.queue:
					timer.Stop()
					next = &job
					continue
				case <-timer.C:
				}
			} else {
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}

		if fromRetry {
			target, retries = popRetry(retries)
		} else {
			next = nil
		}

		if target.directMicroUSD != nil {
			if err := c.recordAndSettle(ctx, target, *target.directMicroUSD); err != nil && ctx.Err() == nil {
				if delay, ok := c.nextRetryDelay(target); ok {
					target.attempt++
					target.readyAt = c.now().Add(delay)
					retries = insertRetry(retries, target)
				} else {
					c.log.Debug("surplus: settle inline charge failed", "row_id", target.rowID, "attempts", target.attempt+1, "err", err)
				}
			}
			continue
		}

		if err := limiter.Wait(ctx); err != nil {
			return
		}

		if c.lookupOne(ctx, target) {
			if delay, ok := c.nextRetryDelay(target); ok {
				target.attempt++
				target.readyAt = c.now().Add(delay)
				retries = insertRetry(retries, target)
			}
		}
	}
}

func (c *Charges) nextRetryDelay(job lookupJob) (time.Duration, bool) {
	if job.directMicroUSD != nil {
		if job.attempt == 0 {
			return c.initialDelay, true
		}
		idx := job.attempt - 1
		if idx < len(c.retryDelays) {
			return c.retryDelays[idx], true
		}
		return 0, false
	}
	if job.attempt < len(c.retryDelays) {
		return c.retryDelays[job.attempt], true
	}
	return 0, false
}

func insertRetry(retries []lookupJob, job lookupJob) []lookupJob {
	idx := len(retries)
	for idx > 0 && job.readyAt.Before(retries[idx-1].readyAt) {
		idx--
	}
	return slices.Insert(retries, idx, job)
}

func popRetry(retries []lookupJob) (lookupJob, []lookupJob) {
	job := retries[0]
	copy(retries, retries[1:])
	retries[len(retries)-1] = lookupJob{}
	retries = retries[:len(retries)-1]
	if len(retries) == 0 {
		return job, nil
	}
	return job, retries
}

// lookupOne executes one GET /v1/requests/{upstreamID} lookup and reports whether the job should be retried.
func (c *Charges) lookupOne(ctx context.Context, job lookupJob) bool {
	if c.secret == nil {
		c.log.Debug("surplus: charge lookup skipped; no key lookup configured", "row_id", job.rowID)
		return false
	}
	secret, err := c.secret(ctx, job.keyID)
	if err != nil || secret == "" {
		if ctx.Err() == nil {
			c.log.Debug("surplus: charge lookup key unavailable", "row_id", job.rowID, "key_id", job.keyID, "err", err)
		}
		return false
	}

	_, canRetry := c.nextRetryDelay(job)

	rawURL := c.baseURL + "/v1/requests/" + url.PathEscape(job.upstreamID)
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(rctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		c.log.Debug("surplus: build charge lookup request", "row_id", job.rowID, "err", redactErr(err, secret))
		return false
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)

	resp, err := c.client.Do(req) //nolint:gosec // G704: URL is DefaultBaseURL or operator-configured REMORA_TEST_SURPLUS_BASE_URL.
	if err != nil {
		if ctx.Err() == nil {
			c.log.Debug("surplus: charge lookup request failed", "row_id", job.rowID, "attempt", job.attempt, "retry", canRetry, "err", redactErr(err, secret))
			return canRetry
		}
		return false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if !canRetry {
			c.log.Debug("surplus: charge lookup giving up", "row_id", job.rowID, "status", resp.StatusCode, "attempts", job.attempt+1)
		}
		return canRetry
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		c.log.Debug("surplus: charge lookup rejected", "row_id", job.rowID, "status", resp.StatusCode)
		return false
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes {
		if ctx.Err() == nil {
			c.log.Debug("surplus: read charge lookup body", "row_id", job.rowID, "err", redactErr(err, secret))
		}
		return false
	}

	micro, ok := parseLookupCost(body)
	if !ok {
		c.log.Debug("surplus: charge lookup body had no buyer_cost_micro", "row_id", job.rowID, "attempt", job.attempt, "retry", canRetry)
		return canRetry
	}

	if err := c.recordAndSettle(ctx, job, micro); err != nil {
		if ctx.Err() == nil {
			c.log.Debug("surplus: settle looked-up charge failed", "row_id", job.rowID, "attempt", job.attempt, "retry", canRetry, "err", err)
			return canRetry
		}
		return false
	}
	return false
}

func (c *Charges) recordAndSettle(ctx context.Context, job lookupJob, micro int64) error {
	c.mu.Lock()
	if e, ok := c.entries[job.key]; ok {
		if e.settled {
			c.mu.Unlock()
			return nil
		}
		e.microUSD = copyInt64Ptr(&micro)
	}
	c.mu.Unlock()

	if c.settle != nil {
		if err := c.settle(ctx, job.rowID, float64(micro)/1e6, stateExact); err != nil {
			return fmt.Errorf("settle %s: %w", job.rowID, err)
		}
	}

	c.mu.Lock()
	if e, ok := c.entries[job.key]; ok {
		e.settled = true
	}
	c.mu.Unlock()
	return nil
}

type lookupResponse struct {
	BuyerCostMicro json.RawMessage `json:"buyer_cost_micro"`
	Usage          *struct {
		BuyerCostMicro json.RawMessage `json:"buyer_cost_micro"`
	} `json:"usage"`
	Data *struct {
		BuyerCostMicro json.RawMessage `json:"buyer_cost_micro"`
		Usage          *struct {
			BuyerCostMicro json.RawMessage `json:"buyer_cost_micro"`
		} `json:"usage"`
	} `json:"data"`
}

func parseLookupCost(body []byte) (int64, bool) {
	var resp lookupResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0, false
	}
	candidates := []json.RawMessage{resp.BuyerCostMicro}
	if resp.Usage != nil {
		candidates = append([]json.RawMessage{resp.Usage.BuyerCostMicro}, candidates...)
	}
	if resp.Data != nil {
		candidates = append(candidates, resp.Data.BuyerCostMicro)
		if resp.Data.Usage != nil {
			candidates = append(candidates, resp.Data.Usage.BuyerCostMicro)
		}
	}
	for _, raw := range candidates {
		if v, ok := parseNonNegInt64JSON(raw); ok {
			return v, true
		}
	}
	return 0, false
}

func parseNonNegInt64JSON(raw json.RawMessage) (int64, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, false
	}
	if s[0] == '"' {
		var unquoted string
		if err := json.Unmarshal(raw, &unquoted); err != nil {
			return 0, false
		}
		s = strings.TrimSpace(unquoted)
	}
	if s == "" || s[0] < '0' || s[0] > '9' {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}
