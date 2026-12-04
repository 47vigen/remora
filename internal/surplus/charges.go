package surplus

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/47vigen/remora/internal/engine/bifrost"
)

const (
	chargeTTL          = 15 * time.Minute
	sweepInterval      = time.Minute
	lookupQueueSize    = 1024
	lookupInitialDelay = 2 * time.Second
	lookupRateInterval = 250 * time.Millisecond
	stateExact         = "exact"
)

var defaultLookupRetryDelays = []time.Duration{
	10 * time.Second,
	30 * time.Second,
	60 * time.Second,
}

// SettleFunc records a late actual charge for a previously unpriced log row.
type SettleFunc func(ctx context.Context, logID string, usd float64, state string) error

type chargeKey struct {
	reqID    string
	provider string
	model    string
}

type chargeEntry struct {
	seenAt     time.Time
	upstreamID string
	keyID      string
	rowID      string
	microUSD   *int64
	ended      bool
	queued     bool
	settled    bool
}

type lookupJob struct {
	key            chargeKey
	rowID          string
	upstreamID     string
	keyID          string
	directMicroUSD *int64 // non-nil when inline charge arrived after Actual already returned unpriced
	readyAt        time.Time
	attempt        int
}

// Charges bridges proxy response headers and the log feed to supply real Surplus per-request charges.
// Inline charges are returned synchronously from Actual; missing or streamed charges are looked up via
// GET /v1/requests/{id} and settled once both the response end and the engine log row are observed.
type Charges struct {
	baseURL      string
	secret       func(ctx context.Context, keyID string) (string, error)
	settle       SettleFunc
	isSurplus    func(provider string) bool
	log          *slog.Logger
	client       *http.Client
	now          func() time.Time
	ttl          time.Duration
	initialDelay time.Duration
	retryDelays  []time.Duration
	rateInterval time.Duration

	mu        sync.Mutex
	entries   map[chargeKey]*chargeEntry
	lastSweep time.Time

	queue chan lookupJob
}

// NewCharges creates a Charges store. A nil log discards.
func NewCharges(
	baseURL string,
	secret func(ctx context.Context, keyID string) (string, error),
	settle SettleFunc,
	isSurplus func(provider string) bool,
	log *slog.Logger,
) *Charges {
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Charges{
		baseURL:      baseURL,
		secret:       secret,
		settle:       settle,
		isSurplus:    isSurplus,
		log:          log,
		client:       &http.Client{Timeout: requestTimeout},
		now:          time.Now,
		ttl:          chargeTTL,
		initialDelay: lookupInitialDelay,
		retryDelays:  slices.Clone(defaultLookupRetryDelays),
		rateInterval: lookupRateInterval,
		entries:      make(map[chargeKey]*chargeEntry),
		queue:        make(chan lookupJob, lookupQueueSize),
	}
}

// Wants reports whether engineProvider is a Surplus provider whose responses should be tracked.
func (c *Charges) Wants(engineProvider string) bool {
	if c == nil || c.isSurplus == nil {
		return false
	}
	return c.isSurplus(engineProvider)
}

// Seen records the upstream request id and optional inline micro-USD charge captured from response headers.
// If the log feed already delivered the row via Actual before headers arrived, Seen merges the metadata and
// either queues an immediate settlement (when an inline charge is present) or lets Ended queue the lookup.
func (c *Charges) Seen(reqID, engineProvider, model, upstreamID, keyID string, microUSD *int64) {
	if reqID == "" || engineProvider == "" {
		return
	}
	now := c.now()
	key := chargeKey{reqID: reqID, provider: engineProvider, model: model}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked(now)
	if e, ok := c.entries[key]; ok && now.Sub(e.seenAt) <= c.ttl {
		e.seenAt = now
		e.upstreamID = upstreamID
		if keyID != "" {
			e.keyID = keyID
		}
		e.microUSD = copyInt64Ptr(microUSD)
		if e.microUSD != nil && e.rowID != "" && !e.settled && !e.queued {
			e.queued = true
			job := lookupJob{
				key:            key,
				rowID:          e.rowID,
				directMicroUSD: copyInt64Ptr(e.microUSD),
				readyAt:        now,
			}
			select {
			case c.queue <- job:
			default:
				c.log.Debug("surplus: charge settle queue full; leaving row unpriced",
					"row_id", e.rowID, "provider", key.provider, "model", key.model)
			}
			return
		}
		c.maybeEnqueueLocked(key, e, now)
		return
	}
	c.entries[key] = &chargeEntry{
		seenAt:     now,
		upstreamID: upstreamID,
		keyID:      keyID,
		microUSD:   copyInt64Ptr(microUSD),
	}
}

// Ended marks the HTTP response body as finished and queues a lookup job if the log row has already arrived.
func (c *Charges) Ended(reqID, engineProvider, model string) {
	if reqID == "" || engineProvider == "" {
		return
	}
	now := c.now()
	key := chargeKey{reqID: reqID, provider: engineProvider, model: model}

	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return
	}
	if now.Sub(e.seenAt) > c.ttl {
		delete(c.entries, key)
		return
	}
	e.seenAt = now
	e.ended = true
	c.maybeEnqueueLocked(key, e, now)
}

// Actual returns the real USD charge for a successful or cancelled Surplus log row. It is idempotent on
// re-delivery. Error/in-progress rows and unknown/pending charges return (0, false).
func (c *Charges) Actual(row bifrost.Log) (float64, bool) {
	if row.Status != "success" && row.Status != "cancelled" {
		return 0, false
	}
	reqID := row.ID
	if row.ParentRequestID != nil && *row.ParentRequestID != "" {
		reqID = *row.ParentRequestID
	}
	if reqID == "" || row.Provider == "" {
		return 0, false
	}

	now := c.now()
	key := chargeKey{reqID: reqID, provider: row.Provider, model: row.Model}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked(now)
	e, ok := c.entries[key]
	if !ok || now.Sub(e.seenAt) > c.ttl {
		// Preserve row metadata in case the log feed arrives before proxy response headers call Seen.
		c.entries[key] = &chargeEntry{
			seenAt: now,
			rowID:  row.ID,
			keyID:  row.SelectedKeyID,
		}
		return 0, false
	}
	if e.microUSD != nil {
		return float64(*e.microUSD) / 1e6, true
	}
	if e.rowID == "" {
		e.rowID = row.ID
	}
	if e.keyID == "" && row.SelectedKeyID != "" {
		e.keyID = row.SelectedKeyID
	}
	c.maybeEnqueueLocked(key, e, now)
	return 0, false
}

func (c *Charges) maybeEnqueueLocked(key chargeKey, e *chargeEntry, now time.Time) {
	if e.microUSD != nil || e.queued || !e.ended || e.upstreamID == "" || e.rowID == "" || e.keyID == "" {
		return
	}
	e.queued = true
	job := lookupJob{
		key:        key,
		rowID:      e.rowID,
		upstreamID: e.upstreamID,
		keyID:      e.keyID,
		readyAt:    now.Add(c.initialDelay),
	}
	select {
	case c.queue <- job:
	default:
		c.log.Debug("surplus: charge lookup queue full; leaving row unpriced",
			"row_id", e.rowID, "provider", key.provider, "model", key.model)
	}
}

func (c *Charges) sweepLocked(now time.Time) {
	if !c.lastSweep.IsZero() && now.Sub(c.lastSweep) < sweepInterval {
		return
	}
	c.lastSweep = now
	for k, e := range c.entries {
		if now.Sub(e.seenAt) > c.ttl {
			delete(c.entries, k)
		}
	}
}
