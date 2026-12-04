package bifrost

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
)

const (
	defaultTailInterval = time.Second
	tailPage            = 200
	// defaultLookback is how far before the newest row seen each poll reaches back. A row is written when its request
	// completes but carries the request's start time, so a long request lands behind rows already seen.
	defaultLookback = 10 * time.Minute
	// maxRunning bounds the requests still in processing that a Tail follows past the lookback.
	maxRunning = 10_000
	// liveNarrow is how far back most polls of a live tail reach; every liveWideEvery-th poll reads the whole lookback
	// for the rows of requests that ran longer than that.
	liveNarrow    = time.Minute
	liveWideEvery = 10
	// livePrimeTimeout bounds the read Subscribe makes when it opens an idle live tail.
	livePrimeTimeout = 10 * time.Second
	// recentModelRetention keeps recently completed OAuth models visible across the tail-to-rollup flush handoff.
	recentModelRetention = 30 * time.Second
)

// LogSource is what a Tail polls; *Client satisfies it.
type LogSource interface {
	SearchLogs(ctx context.Context, f LogFilter) (LogPage, error)
	GetLog(ctx context.Context, id string) (Log, error)
}

// Tail follows the front door's request log by polling it, since the engine pushes no log rows. It delivers each
// completed row once to every subscriber, polls only while someone is subscribed, and never blocks on a subscriber:
// rows that do not fit a subscriber's channel wait in its backlog and are handed over on later polls.
type Tail struct {
	src      LogSource
	interval time.Duration
	lookback time.Duration
	status   []string // the row statuses each poll asks for; nil = every row
	live     bool     // see Live
	log      *slog.Logger
	now      func() time.Time

	mu                   sync.Mutex
	subs                 map[int]*subscriber
	nextID               int
	firstWindow, settled time.Time
	polled               time.Time
	activeModels         []string

	// Poll state, touched only with pollMu held: by Run's goroutine, and by Subscribe when it primes a live tail.
	pollMu                    sync.Mutex
	cursor                    time.Time               // latest completed poll's start or newest delivered row, whichever is later
	resume                    time.Time               // last row delivered in an unfinished scan, even if older than cursor
	seen                      map[string]time.Time    // delivered row id → its timestamp
	running                   map[string]runningEntry // id of a row seen in processing → its timestamp & model, followed until it completes
	recentModels              map[string]time.Time    // OAuth model recently seen in processing → when last active
	narrow                    int                     // live polls since the last one that read the whole lookback
	backoff                   time.Duration
	retryAt                   time.Time
	scanStart, coveredThrough time.Time
}

type runningEntry struct {
	ts       time.Time
	provider string
	model    string
}

// subscriber is one subscription: its channel and up to backlog rows that did not fit it yet.
type subscriber struct {
	ch      chan Log
	pending []Log
	backlog int
}

// flush moves pending rows into the channel while it has room.
func (s *subscriber) flush() {
	for len(s.pending) > 0 {
		select {
		case s.ch <- s.pending[0]:
			s.pending = s.pending[1:]
		default:
			return
		}
	}
	s.pending = nil
}

// NewTail returns a Tail over src that polls every interval (1s when interval ≤ 0) for rows of the given statuses
// (nil = every row). A nil log discards.
func NewTail(src LogSource, interval time.Duration, status []string, log *slog.Logger) *Tail {
	if interval <= 0 {
		interval = defaultTailInterval
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Tail{
		src: src, interval: interval, lookback: defaultLookback, status: status, log: log, now: time.Now,
		subs: map[int]*subscriber{}, seen: map[string]time.Time{}, running: map[string]runningEntry{}, recentModels: map[string]time.Time{},
	}
}

// Live tunes the tail for viewers of the log. A viewer wants what completes from now on, and it has the page it loaded
// for the rest, so when a viewer arrives at an idle tail Subscribe first reads the rows that exist, before the viewer
// is registered, and what completes after that reaches it.
// And most polls read only the last liveNarrow rather than the whole lookback: a row is written when its request
// completes and carries the start time, so a request that ran longer than that shows up on the next poll that reads
// everything, at most liveWideEvery polls later.
func (t *Tail) Live() *Tail {
	t.live = true
	return t
}

// Subscribe returns a channel of completed rows with room for buffer rows, and a function that ends the
// subscription. Up to backlog more rows wait in the tail and are handed over on later polls, so a subscriber that
// falls behind loses nothing; one that falls further behind is dropped: its channel is closed. The cancel function is
// safe to call more than once and after a drop. ctx bounds the read that primes an idle live tail (see Live).
func (t *Tail) Subscribe(ctx context.Context, buffer, backlog int) (<-chan Log, func()) {
	if buffer < 1 {
		buffer = 1
	}
	ch := make(chan Log, buffer)
	if t.live {
		// Holding pollMu until the viewer is registered keeps Run from treating the tail as idle in between.
		t.pollMu.Lock()
		defer t.pollMu.Unlock()
		if t.cursor.IsZero() && t.subscribers() == 0 && !time.Now().Before(t.retryAt) {
			pctx, cancel := context.WithTimeout(ctx, livePrimeTimeout)
			t.poll(pctx)
			cancel()
		}
	}
	t.mu.Lock()
	id := t.nextID
	t.nextID++
	t.subs[id] = &subscriber{ch: ch, backlog: backlog}
	t.mu.Unlock()
	return ch, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if s, ok := t.subs[id]; ok {
			delete(t.subs, id)
			close(s.ch)
		}
	}
}

// Coverage returns the start of the first successful scan (even on an empty log) and the point before which
// an up-to-date subscriber can checkpoint. An undrained subscription cannot checkpoint yet.
func (t *Tail) Coverage(rows <-chan Log) (first, settled time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(rows) == 0 {
		for _, s := range t.subs {
			if s.ch == rows && len(s.pending) == 0 {
				return t.firstWindow, t.settled
			}
		}
	}
	return t.firstWindow, time.Time{}
}

// ModelState returns the latest completed poll's timestamp and the sorted list of OAuth models currently in flight
// or recently completed, once rows has drained. An undrained subscription receives zero polled time.
func (t *Tail) ModelState(rows <-chan Log) (polled time.Time, active []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(rows) == 0 {
		for _, s := range t.subs {
			if s.ch == rows && len(s.pending) == 0 {
				return t.polled, slices.Clone(t.activeModels)
			}
		}
	}
	return time.Time{}, nil
}

// Run polls while subscribed, spacing retries farther apart after failed polls.
func (t *Tail) Run(ctx context.Context) {
	timer := time.NewTimer(t.interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			t.pollMu.Lock()
			delay := t.interval
			switch {
			case t.subscribers() > 0:
				if !time.Now().Before(t.retryAt) {
					t.poll(ctx)
				}
				if wait := time.Until(t.retryAt); wait > 0 {
					delay = wait
					if t.live { // Keep noticing when the last viewer leaves during backoff.
						delay = min(delay, t.interval)
					}
				}
			case t.live:
				t.cursor = time.Time{}
				t.resume = time.Time{}
				clear(t.seen)
				clear(t.running)
				clear(t.recentModels)
			}
			t.pollMu.Unlock()
			timer.Reset(delay)
		}
	}
}

func (t *Tail) subscribers() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.subs)
}

// poll flushes the backlog, then reads the overlapping window (or resumes an unfinished scan) page by page.
// On success the cursor advances at least to the poll's start, even if a status filter matched no rows.
// Rows seen in processing that fall behind the window are fetched individually until they complete.
func (t *Tail) poll(ctx context.Context) {
	t.deliver()
	began := t.now()
	from := t.cursor
	fresh := t.live && from.IsZero()
	wide := !t.live || from.IsZero() || !t.resume.IsZero() || t.narrow >= liveWideEvery-1
	if from.IsZero() {
		from = began
	}
	back := t.lookback
	if wide {
		t.narrow = 0
	} else {
		back = min(back, liveNarrow)
		t.narrow++
	}
	start := from.Add(-back)
	if !t.resume.IsZero() {
		start = t.resume // inclusive so unseen rows tied at this timestamp are not skipped
	}
	floor := began.Add(-t.lookback - t.interval)
	if start.Before(floor) {
		start = floor
	}
	if !t.live && (t.resume.IsZero() || start.After(t.resume)) {
		t.scanStart = start
	}
	for id, ts := range t.seen {
		if ts.Before(floor) {
			delete(t.seen, id)
		}
	}
	for offset := 0; ; offset += tailPage {
		page, err := t.src.SearchLogs(ctx, LogFilter{
			Start: &start, Status: t.status, Limit: tailPage, Offset: offset, SortBy: "timestamp", Order: "asc", NoContent: true,
		})
		if err != nil {
			if ctx.Err() == nil {
				wait := min(max(2*t.backoff, time.Second), time.Minute)
				if wait != t.backoff {
					t.log.WarnContext(ctx, "reading the request log failed", "err", err, "retry_in", wait)
				}
				t.backoff = wait
				t.retryAt = time.Now().Add(wait)
			}
			return
		}
		for _, l := range page.Logs {
			if l.Status == "processing" {
				t.follow(l, began)
				continue
			}
			t.finishRunning(l.ID, began)
			if _, ok := t.seen[l.ID]; ok {
				continue
			}
			t.seen[l.ID] = l.Timestamp
			if l.Timestamp.After(t.resume) {
				t.resume = l.Timestamp
			}
			if !fresh {
				t.deliver(l)
			}
		}
		if t.resume.After(t.cursor) {
			t.cursor = t.resume
		}
		if len(page.Logs) < tailPage {
			break
		}
	}
	if wide {
		t.recheck(ctx, start, began)
	}
	if !t.live {
		t.markCoverage(began)
	}
	if t.backoff > 0 {
		t.log.InfoContext(ctx, "reading the request log recovered")
		t.backoff = 0
		t.retryAt = time.Time{}
	}
	t.resume = time.Time{}
	if began.After(t.cursor) {
		t.cursor = began
	}
}

// markCoverage never checkpoints across a gap created by the clamp, or past a request still in flight.
func (t *Tail) markCoverage(began time.Time) {
	if !t.coveredThrough.IsZero() && t.scanStart.After(t.coveredThrough) {
		return
	}
	t.coveredThrough = began
	settled := t.scanStart
	activeSet := map[string]struct{}{}
	for _, e := range t.running {
		if e.ts.Before(settled) {
			settled = e.ts
		}
		if e.provider == OAuthProvider && e.model != "" {
			activeSet[e.model] = struct{}{}
		}
	}
	cutoff := began.Add(-recentModelRetention)
	for m, at := range t.recentModels {
		if at.Before(cutoff) {
			delete(t.recentModels, m)
			continue
		}
		activeSet[m] = struct{}{}
	}
	active := make([]string, 0, len(activeSet))
	for m := range activeSet {
		active = append(active, m)
	}
	slices.Sort(active)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.firstWindow.IsZero() {
		t.firstWindow = t.scanStart
	}
	t.settled = settled
	t.polled = began
	t.activeModels = active
}

// follow remembers a row in processing, forgetting the oldest one when maxRunning are followed already.
func (t *Tail) follow(l Log, now time.Time) {
	if _, ok := t.running[l.ID]; !ok && len(t.running) >= maxRunning {
		oldest := ""
		for id, e := range t.running {
			if oldest == "" || e.ts.Before(t.running[oldest].ts) {
				oldest = id
			}
		}
		delete(t.running, oldest)
	}
	t.running[l.ID] = runningEntry{ts: l.Timestamp, provider: l.Provider, model: l.Model}
	if l.Provider == OAuthProvider && l.Model != "" {
		t.recentModels[l.Model] = now
	}
}

func (t *Tail) finishRunning(id string, now time.Time) {
	e, ok := t.running[id]
	if !ok {
		return
	}
	delete(t.running, id)
	if e.provider == OAuthProvider && e.model != "" {
		t.recentModels[e.model] = now
	}
}

// recheck fetches each followed row older than start, which the window no longer reads, and delivers it once it has
// completed. A row the engine no longer has is forgotten.
func (t *Tail) recheck(ctx context.Context, start, now time.Time) {
	for id, e := range t.running {
		if !e.ts.Before(start) {
			continue
		}
		l, err := t.src.GetLog(ctx, id)
		switch {
		case errors.Is(err, ErrNotFound):
			t.finishRunning(id, now)
		case err != nil:
			if ctx.Err() == nil {
				t.log.WarnContext(ctx, "reading a request-log row failed", "id", id, "err", err)
			}
			return
		case l.Status != "processing":
			t.finishRunning(id, now)
			t.seen[id] = l.Timestamp
			t.deliver(l)
		}
	}
}

// deliver queues ls for every subscriber and hands each as many waiting rows as its channel has room for, without
// blocking. A subscriber whose waiting rows outgrow its backlog is dropped.
func (t *Tail) deliver(ls ...Log) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, s := range t.subs {
		s.pending = append(s.pending, ls...)
		s.flush()
		if len(s.pending) > s.backlog {
			delete(t.subs, id)
			close(s.ch)
			t.log.Warn("dropped a request-log subscriber that fell behind")
		}
	}
}
