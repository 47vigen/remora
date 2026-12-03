package surplus

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/47vigen/remora/internal/quota"
)

// DefaultBaseURL is the public Surplus Intelligence host root; /api/markets and /v1 sit beside each other.
const DefaultBaseURL = "https://api.surplusintelligence.ai"

// Polling cadence bounds.
const (
	MinInterval     = 5 * time.Minute
	DefaultInterval = 5 * time.Minute
)

const (
	modelsRefreshInterval = 24 * time.Hour
	requestTimeout        = 30 * time.Second
	maxResponseBytes      = 16 << 20
)

// Account identifies a Surplus provider and its first enabled key.
type Account struct {
	Provider, KeyID, Secret string
}

// Config configures the Surplus market, model and balance Worker.
type Config struct {
	BaseURL  string                                     // DefaultBaseURL unless overridden
	Interval time.Duration                              // DefaultInterval when <= 0
	Client   *http.Client                               // default client with timeout when nil
	OnCredit func(ctx context.Context, provider string) // called when a balance read returns > 0
}

// Worker periodically reads /api/markets, per-provider /v1/payments/balance,
// and daily /v1/models from Surplus, keeping the last good snapshot on failure.
type Worker struct {
	cfg       Config
	baseURL   string
	interval  time.Duration
	spacing   time.Duration
	client    *http.Client
	providers func(context.Context) ([]Account, error)
	log       *slog.Logger
	now       func() time.Time

	readyOnce sync.Once
	ready     chan struct{}
	wake      chan struct{}

	mu          sync.RWMutex
	rawMarkets  map[string]Quote
	markets     map[string]Quote
	marketsAt   time.Time
	marketsErr  string
	models      []string
	modelDirect map[string]directPrices
	modelsAt    time.Time
	balances    map[string]Balance
	onUpdate    []func()
}

// NewWorker returns a Worker configured with cfg. A nil log discards.
func NewWorker(cfg Config, providers func(context.Context) ([]Account, error), log *slog.Logger) *Worker {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: requestTimeout}
	}
	if providers == nil {
		providers = func(context.Context) ([]Account, error) { return nil, nil }
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Worker{
		cfg:       cfg,
		baseURL:   baseURL,
		interval:  interval,
		spacing:   quota.Spacing,
		client:    client,
		providers: providers,
		log:       log,
		now:       time.Now,
		ready:     make(chan struct{}),
		wake:      make(chan struct{}, 1),
		balances:  make(map[string]Balance),
	}
}

// Run polls at once and then every cfg.Interval until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		w.tick(ctx)
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-t.C:
		}
	}
}

// Wake schedules an immediate poll instead of waiting for the next interval tick.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// RefreshBalance immediately reads /v1/payments/balance for provider when it is a configured Surplus provider,
// updating the cached balance and firing OnCredit if credit > 0.
func (w *Worker) RefreshBalance(ctx context.Context, provider string) bool {
	if provider == "" {
		return false
	}
	accts, err := w.providers(ctx)
	if err != nil {
		if ctx.Err() == nil {
			w.log.Warn("surplus: list providers", "err", err)
		}
		return false
	}
	for _, acct := range accts {
		if acct.Provider == provider {
			w.refreshOneBalance(ctx, acct)
			return true
		}
	}
	return false
}

// Ready returns a channel that closes once after the first successful /api/markets read.
func (w *Worker) Ready() <-chan struct{} {
	return w.ready
}

// IsReady reports whether at least one /api/markets snapshot has been loaded.
func (w *Worker) IsReady() bool {
	select {
	case <-w.ready:
		return true
	default:
		return false
	}
}

// OnUpdate registers fn to run after each successful /api/markets refresh, outside the worker lock.
func (w *Worker) OnUpdate(fn func()) {
	if fn == nil {
		return
	}
	w.mu.Lock()
	w.onUpdate = append(w.onUpdate, fn)
	w.mu.Unlock()
}

// Market returns the last good quote for model, if present.
func (w *Worker) Market(model string) (Quote, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	q, ok := w.markets[model]
	if !ok {
		return Quote{}, false
	}
	return cloneQuote(q), true
}

// Markets returns a copy of the last good market snapshot and its fetch time.
func (w *Worker) Markets() (map[string]Quote, time.Time) {
	m, at, _ := w.MarketStatus()
	return m, at
}

// LastError returns the error from the most recent /api/markets read, or "".
func (w *Worker) LastError() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.marketsErr
}

// MarketStatus atomically returns the last good snapshot, its fetch time, and the last market error.
func (w *Worker) MarketStatus() (map[string]Quote, time.Time, string) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make(map[string]Quote, len(w.markets))
	for k, q := range w.markets {
		out[k] = cloneQuote(q)
	}
	return out, w.marketsAt, w.marketsErr
}

// Models returns the sorted model IDs from the last good /v1/models read.
func (w *Worker) Models() []string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if len(w.models) == 0 {
		return nil
	}
	return slices.Clone(w.models)
}

// Balance returns the last recorded balance for provider.
func (w *Worker) Balance(provider string) (Balance, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	b, ok := w.balances[provider]
	return b, ok
}

func (w *Worker) directPrice(model string) (in, out int64, cacheRead, cacheWrite *int64, ok bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if q, found := w.markets[model]; found && q.DirectInput != nil && q.DirectOutput != nil {
		return *q.DirectInput, *q.DirectOutput, copyInt64Ptr(q.DirectCacheRead), copyInt64Ptr(q.DirectCacheWrite), true
	}
	if dp, found := w.modelDirect[model]; found && dp.input != nil && dp.output != nil {
		return *dp.input, *dp.output, copyInt64Ptr(dp.cacheRead), copyInt64Ptr(dp.cacheWrite), true
	}
	return 0, 0, nil, nil, false
}

func (w *Worker) tick(ctx context.Context) {
	accts, err := w.providers(ctx)
	if err != nil {
		if ctx.Err() == nil {
			w.log.Warn("surplus: list providers", "err", err)
		}
		return
	}
	w.pruneBalances(accts)
	if len(accts) == 0 {
		return
	}

	w.refreshMarkets(ctx)
	if ctx.Err() != nil {
		return
	}

	w.refreshBalances(ctx, accts)
	if ctx.Err() != nil {
		return
	}

	if w.modelsNeedRefresh() {
		w.refreshModels(ctx, accts[0])
	}
}

func (w *Worker) pruneBalances(accts []Account) {
	active := make(map[string]struct{}, len(accts))
	for _, a := range accts {
		active[a.Provider] = struct{}{}
	}
	w.mu.Lock()
	for p := range w.balances {
		if _, ok := active[p]; !ok {
			delete(w.balances, p)
		}
	}
	w.mu.Unlock()
}

func (w *Worker) refreshMarkets(ctx context.Context) {
	body, err := w.fetchJSON(ctx, w.baseURL+"/api/markets", "")
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		w.mu.Lock()
		w.marketsErr = err.Error()
		w.mu.Unlock()
		w.log.Warn("surplus: fetch markets", "err", err)
		return
	}
	parsed, err := parseMarkets(body)
	if err != nil {
		w.mu.Lock()
		w.marketsErr = err.Error()
		w.mu.Unlock()
		w.log.Warn("surplus: parse markets", "err", err)
		return
	}
	now := w.now().UTC()
	w.mu.Lock()
	w.rawMarkets = parsed
	w.markets = mergeDirectPrices(parsed, w.modelDirect)
	w.marketsAt = now
	w.marketsErr = ""
	cbs := slices.Clone(w.onUpdate)
	w.mu.Unlock()
	w.readyOnce.Do(func() { close(w.ready) })
	for _, fn := range cbs {
		fn()
	}
}

func (w *Worker) refreshBalances(ctx context.Context, accts []Account) {
	for i, acct := range accts {
		if i > 0 && w.spacing > 0 {
			timer := time.NewTimer(w.spacing)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		w.refreshOneBalance(ctx, acct)
		if ctx.Err() != nil {
			return
		}
	}
}

func (w *Worker) refreshOneBalance(ctx context.Context, acct Account) {
	// Capture the conservative observation timestamp before issuing the HTTP request so an in-flight balance check
	// that started before a 402 cannot lift cooling started while the request was in flight.
	startedAt := w.now().UTC()
	body, err := w.fetchJSON(ctx, w.baseURL+"/v1/payments/balance", acct.Secret)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		w.recordBalanceErr(acct.Provider, redactString(err.Error(), acct.Secret))
		w.log.Warn("surplus: fetch balance", "provider", acct.Provider, "err", redactString(err.Error(), acct.Secret))
		return
	}
	credit, err := parseBalance(body)
	if err != nil {
		w.recordBalanceErr(acct.Provider, err.Error())
		w.log.Warn("surplus: parse balance", "provider", acct.Provider, "err", err)
		return
	}
	w.mu.Lock()
	w.balances[acct.Provider] = Balance{
		CreditMicroUSD: credit,
		CheckedAt:      startedAt,
	}
	w.mu.Unlock()
	if credit > 0 && w.cfg.OnCredit != nil {
		w.cfg.OnCredit(ctx, acct.Provider)
	}
}

func (w *Worker) recordBalanceErr(provider, errMsg string) {
	now := w.now().UTC()
	w.mu.Lock()
	b := w.balances[provider]
	b.CheckedAt = now
	b.Err = errMsg
	w.balances[provider] = b
	w.mu.Unlock()
}

func (w *Worker) modelsNeedRefresh() bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if len(w.models) == 0 || w.modelsAt.IsZero() {
		return true
	}
	return w.now().UTC().Sub(w.modelsAt) >= modelsRefreshInterval
}

func (w *Worker) refreshModels(ctx context.Context, acct Account) {
	body, err := w.fetchJSON(ctx, w.baseURL+"/v1/models", acct.Secret)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		w.log.Warn("surplus: fetch models", "provider", acct.Provider, "err", redactString(err.Error(), acct.Secret))
		return
	}
	ids, direct, err := parseModels(body)
	if err != nil {
		w.log.Warn("surplus: parse models", "provider", acct.Provider, "err", err)
		return
	}
	now := w.now().UTC()
	w.mu.Lock()
	w.models = ids
	w.modelDirect = direct
	w.modelsAt = now
	if w.rawMarkets != nil {
		w.markets = mergeDirectPrices(w.rawMarkets, direct)
	}
	w.mu.Unlock()
}

func (w *Worker) fetchJSON(ctx context.Context, rawURL, secret string) ([]byte, error) {
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(rctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("request %s: %w", rawURL, redactErr(err, secret))
	}
	req.Header.Set("Accept", "application/json")
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}

	resp, err := w.client.Do(req) //nolint:gosec // G704: URL is DefaultBaseURL or operator-configured REMORA_TEST_SURPLUS_BASE_URL.
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", rawURL, redactErr(err, secret))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("get %s: status %d", rawURL, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rawURL, redactErr(err, secret))
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("read %s: body exceeds %d bytes", rawURL, maxResponseBytes)
	}
	return body, nil
}

func redactString(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[REDACTED]")
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

func redactErr(err error, secret string) error {
	if secret == "" || err == nil || !strings.Contains(err.Error(), secret) {
		return err
	}
	return &redactedError{msg: redactString(err.Error(), secret), err: err}
}
