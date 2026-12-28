package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/47vigen/remora/internal/accounts"
	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/api"
	"github.com/47vigen/remora/internal/auth"
	"github.com/47vigen/remora/internal/config"
	"github.com/47vigen/remora/internal/cooling"
	"github.com/47vigen/remora/internal/cost"
	"github.com/47vigen/remora/internal/costroute"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/engine/cliproxyapi"
	"github.com/47vigen/remora/internal/mcp"
	"github.com/47vigen/remora/internal/prices"
	"github.com/47vigen/remora/internal/proxy"
	"github.com/47vigen/remora/internal/quota"
	"github.com/47vigen/remora/internal/reconcile"
	"github.com/47vigen/remora/internal/soniox"
	"github.com/47vigen/remora/internal/stats"
	"github.com/47vigen/remora/internal/store"
	"github.com/47vigen/remora/internal/supervise"
	"github.com/47vigen/remora/internal/surplus"
)

const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second // closes a client's idle keep-alive connection
	// sweepMargin keeps the speech sweeper off a job a live request still waits on.
	sweepMargin = 10 * time.Minute
)

// runServe implements `remora serve`.
func runServe(ctx context.Context, lookupEnv func(string) (string, bool), stderr io.Writer) int {
	cfg, err := config.LoadLookup(lookupEnv)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	logger := newServeLogger(stderr, cfg.LogLevel)
	if err := serve(ctx, cfg, logger); err != nil {
		logger.Error("serve failed", "err", err)
		return 1
	}
	return 0
}

// newServeLogger logs JSON records to w through the same scrubber as /v1, so engine names and keys in an error
// chain (a failed reconcile, say) never reach the operator's log. slog writes each record in one Write.
func newServeLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(slog.NewJSONHandler(scrubWriter{w}, &slog.HandlerOptions{Level: level}))
}

// serve prepares the data directory, the store and the engine credentials, starts the engines and then serves the
// public listener until ctx ends. It shuts down the listener, then the engines, then the store.
func serve(ctx context.Context, cfg config.Config, logger *slog.Logger) (err error) {
	cfg.MemoryLimit = supervise.MemoryLimit(os.ReadFile)
	if n := selfMemoryLimit(cfg.MemoryLimit, os.Getenv); n > 0 {
		debug.SetMemoryLimit(n)
	}
	// The stop budget starts on the signal, not while remora is serving.
	stopCtx, stopCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer stopCancel()
	stopTimer := context.AfterFunc(ctx, func() {
		timer := time.AfterFunc(cfg.StopTimeout(), stopCancel)
		<-stopCtx.Done()
		timer.Stop()
	})
	defer stopTimer()

	if err := prepareDataDir(cfg.DataDir); err != nil {
		return fmt.Errorf("prepare data dir: %w", err)
	}

	st, err := store.Open(ctx, cfg.DBPath())
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close store: %w", cerr))
		}
	}()

	rollup, statsErr := stats.Open(ctx, filepath.Join(cfg.DataDir, "stats.db"))
	if statsErr != nil {
		logger.Error("request stats unavailable", "err", statsErr)
	} else {
		defer func() {
			if cerr := rollup.Close(); cerr != nil {
				logger.Warn("closing request stats failed", "err", cerr)
			}
		}()
	}

	pw, err := auth.EnsureAdmin(ctx, st, cfg.AdminPassword)
	if err != nil {
		return fmt.Errorf("ensure admin: %w", err)
	}
	if pw != "" {
		logger.Log(ctx, passwordLogLevel(ctx, logger), "admin password generated; it is shown only this once", "password", pw)
	}

	// Secrets at rest: load (or create) the master key before anything else needs the sealer.
	if err := setSealer(st, cfg); err != nil {
		return fmt.Errorf("master key: %w", err)
	}
	creds, err := supervise.EnsureCredentials(ctx, st)
	if err != nil {
		return fmt.Errorf("ensure engine credentials: %w", err)
	}
	if err := st.Refresh(ctx); err != nil {
		logger.Error("store: build the key and alias snapshot; reads use the database", "err", err)
	}
	stored, err := st.AccountStrategies(ctx)
	if err != nil {
		return fmt.Errorf("read account strategies: %w", err)
	}
	cliproxy, err := supervise.CLIProxyAPIEngine(cfg, creds, accounts.EngineStrategies(stored))
	if err != nil {
		return fmt.Errorf("render engine config: %w", err)
	}
	frontDoorEngine, err := supervise.BifrostEngine(cfg, creds)
	if err != nil {
		return fmt.Errorf("render engine config: %w", err)
	}

	versions, err := supervise.LoadVersions(filepath.Join(cfg.EngineDir, "versions.json"))
	if err != nil {
		return fmt.Errorf("load engine versions: %w", err)
	}

	// The speech adapter listens before the engines start, since the front door sends transcriptions to it. It
	// stops after the engines, and its sweeper before the store closes.
	stopSpeech, err := startSpeech(ctx, cfg, st, logger)
	if err != nil {
		return err
	}
	defer stopSpeech(stopCtx)

	sup := supervise.New(slog.New(proxy.RedactEngineLogs(logger.Handler(), st.RedactSecrets)), versions, supervise.Options{})
	defer func() {
		if serr := sup.Stop(stopCtx); serr != nil {
			err = errors.Join(err, fmt.Errorf("stop engines: %w", serr))
		}
	}()
	// The OAuth engine starts first because the front door calls it; it stops last.
	if err := sup.Start(ctx, cliproxy, frontDoorEngine); err != nil {
		return fmt.Errorf("start engines: %w", err)
	}

	// Reconcile the front door now that it is healthy, before the listener opens, so /v1 never meets an engine that
	// lags the store (a fresh or wiped engine data directory). A failure is logged, not fatal: the timer retries,
	// and /v1 stays closed (503) until a pass succeeds.
	// The OAuth engine is reconciled in the same pass, before the front door: its settings and accounts first.
	// Cooling leaves failing alias members out of the compiled rules; a change recompiles through Sync.
	accts := accounts.New(accountsEngine(cfg, creds), st, logger)
	fd := frontDoor(cfg, creds)
	rec := newReconciler(cfg, st, fd, logger, sup)
	withOAuth(rec, cfg, creds.CLIProxyAPIKey)
	rec.Also = []func(context.Context) error{accts.Reconcile}
	var surplusSet surplusProviders
	if _, err := surplusSet.refresh(ctx, st); err != nil {
		return fmt.Errorf("load surplus providers: %w", err)
	}
	cooler := cooling.New(cooling.Config{
		Threshold: cfg.Cooling.Count429, Window: cfg.Cooling.Window429, Default: cfg.Cooling.Default,
		SubscriptionDefault: cfg.Cooling.SubscriptionDefault,
		ProviderWide:        surplusSet.has,
		Keys:                st,
	}, rec.Sync, nil, logger)
	if err := cooler.Restore(ctx, st); err != nil {
		return err
	}
	if err := accts.LoadAvailability(ctx); err != nil && ctx.Err() == nil {
		logger.Warn("initial account availability unknown; retrying on the poll", "err", err)
	}
	rec.Filter = func(chain []alias.Target) ([]alias.Target, []string) {
		available, skipped := accts.Available(chain)
		return cooler.Filter(available), skipped
	}
	rec.KeyLive = cooler.KeyLive
	rec.SplitSlow = cooler.SplitSlow
	// Every committed pass hands the spreading aliases' live chains to the proxy, so it never names a member
	// without a rule.
	costSince, err := ensureCostSince(ctx, st, time.Now)
	if err != nil {
		return fmt.Errorf("cost_since setting: %w", err)
	}
	priceWorker := &prices.Worker{
		URL:      cfg.PricesURL,
		Interval: cfg.PricesInterval,
		Store:    st,
		Log:      logger,
	}
	if err := priceWorker.Load(ctx); err != nil {
		return fmt.Errorf("load price catalog: %w", err)
	}
	pricer := cost.New(cost.Deps{
		Providers: func(ctx context.Context) ([]store.Provider, error) {
			var out []store.Provider
			err := st.Read(ctx, func(tx *store.Tx) error {
				var rerr error
				out, rerr = tx.Providers(ctx)
				return rerr
			})
			return out, err
		},
		Billings:  st.Billings,
		Overrides: st.PriceOverrides,
		Catalog:   priceWorker.Current,
		Since:     costSince,
	})
	if err := pricer.Refresh(ctx); err != nil {
		return fmt.Errorf("refresh cost pricer: %w", err)
	}
	var surplusWorker *surplus.Worker
	surplusWorker = surplus.NewWorker(surplus.Config{
		BaseURL:  cfg.SurplusBaseURL,
		Interval: cfg.SurplusInterval,
		OnCredit: func(ctx context.Context, provider string) {
			observedAt := time.Now().UTC()
			if b, ok := surplusWorker.Balance(provider); ok && !b.CheckedAt.IsZero() {
				observedAt = b.CheckedAt
			}
			if err := cooler.Lift(ctx, alias.Target{Provider: provider, Model: alias.AnyModel}, observedAt); err != nil && ctx.Err() == nil {
				logger.Warn("cooling: lift provider-wide cooldown", "provider", provider, "err", err)
			}
		},
	}, func(ctx context.Context) ([]surplus.Account, error) {
		return surplusAccounts(ctx, st)
	}, logger)
	surplusCharges := surplus.NewCharges(
		cfg.SurplusBaseURL,
		func(ctx context.Context, keyID string) (string, error) {
			return providerKeySecret(ctx, st, keyID)
		},
		func(ctx context.Context, logID string, usd float64, state string) error {
			settled, err := st.SettleRequestCost(ctx, logID, usd, state)
			if err != nil {
				return err
			}
			if settled && rollup != nil {
				return rollup.SettleActualCost(ctx, logID, usd)
			}
			return nil
		},
		surplusSet.has,
		logger,
	)
	pricer.SetSource(cost.ModeSurplus, surplusCharges)
	pricer.SetEquivalentSource(cost.ModeSurplus, surplus.NewEquivalent(surplusWorker))
	picker := proxy.NewPicker(nil, nil)
	rec.Publish = func(chains map[string]alias.Chain) {
		picker.SetChains(chains)
		if err := pricer.Refresh(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("refresh cost pricer failed", "err", err)
		}
		if added, err := surplusSet.refresh(ctx, st); err != nil && ctx.Err() == nil {
			logger.Warn("refresh surplus providers failed", "err", err)
		} else if added {
			surplusWorker.Wake()
		}
	}
	var tokensByRule func(context.Context, time.Time) (map[string]stats.Mix, error)
	if rollup != nil {
		tokensByRule = rollup.TokensByRule
	}
	ranker := wireCostRanker(rec, surplusWorker, &surplusSet, tokensByRule)
	if err := rec.SyncAll(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logger.Error("initial reconcile failed; retrying on the timer", "err", err)
	}
	refreshInitialCostMix(ctx, ranker, rec.Sync, logger)
	// These loops end before the engines stop and the stores close.
	rctx, rcancel := context.WithCancel(ctx)
	var loops sync.WaitGroup
	loops.Go(func() { rec.Run(rctx) })
	loops.Go(func() { priceWorker.Run(rctx) })
	// Cooling, stats and log viewers each follow the content-free log with their own tail. Cooling reads error rows on
	// its own tail so member and 429 cooling never waits behind all traffic, and also reads rotated non-error rows from
	// statsTail so a key that failed before another key served the request is still seen.
	coolTail := bifrost.NewTail(fd, cfg.Cooling.Poll, []string{"error", "processing"}, logger)
	statsTail := bifrost.NewTail(fd, cfg.Cooling.Poll, nil, logger)
	liveTail := bifrost.NewTail(fd, cfg.Cooling.Poll, nil, logger).Live()
	retentionDays := cfg.LogRetentionDays
	if retentionDays < 1 {
		retentionDays = config.DefaultLogRetentionDays
	}
	if rollup != nil {
		loops.Go(stats.StartFeed(rctx, rollup, fd, statsTail, cfg.StatsBackfillPace, retentionDays, costSink{pricer: pricer, store: st}, logger))
	}
	loops.Go(func() {
		supervise.RunLogVacuum(rctx, filepath.Join(cfg.DataDir, "bifrost", "logs.db"), time.Hour, logger)
	})
	loops.Go(func() { runCooling(rctx, cooler, coolTail, statsTail, fd, logger) })
	loops.Go(func() { coolTail.Run(rctx) })
	loops.Go(func() { statsTail.Run(rctx) })
	loops.Go(func() { liveTail.Run(rctx) })
	availability := make(chan struct{}, 1) // coalesces availability changes into one pending sync
	qs := quota.New(accountsEngine(cfg, creds), st, quota.Config{
		Interval: cfg.QuotaInterval, BaseURL: cfg.QuotaBaseURL,
		OnAccounts: func(_ context.Context, rows []store.Account, creds []cliproxyapi.Credential) {
			if accts.ObserveAvailability(rows, creds) {
				select { // never reconcile inside the quota round: it would stall polling and queue ahead of cooling
				case availability <- struct{}{}:
				default:
				}
			}
		},
	}, logger)
	loops.Go(func() {
		for {
			select {
			case <-rctx.Done():
				return
			case <-availability:
				if err := rec.Sync(rctx); err != nil && rctx.Err() == nil {
					logger.Warn("reconcile account availability; retrying on the timer", "err", err)
				}
			}
		}
	})
	accts.OnChange = qs.Wake
	loops.Go(func() { qs.Run(rctx) })
	startCostSync(rctx, &loops, ranker, surplusWorker, rec.Sync, logger)
	loops.Go(func() { surplusWorker.Run(rctx) })
	loops.Go(func() { surplusCharges.Run(rctx) })
	defer func() {
		rcancel()
		loops.Wait()
	}()

	upstream, err := url.Parse(frontDoorURL(cfg))
	if err != nil {
		return fmt.Errorf("front door url: %w", err)
	}
	mux := http.NewServeMux()
	api.RegisterHealthz(mux, sup, accts)
	authSvc := auth.NewService(st, nil)
	defer authSvc.StartTokenTouches(stopCtx, logger)()
	var (
		statsSrc api.StatsSource // a nil *stats.Store would make a non-nil interface
		keyUsage func(context.Context, time.Time) (map[string]stats.KeyUse, error)
	)
	if rollup != nil {
		statsSrc = rollup
		keyUsage = rollup.KeyUsage
	}
	mgmt := api.New(api.Deps{
		Providers:   api.NewProviders(st, rec, fd, soniox.NewClient(cfg.SonioxBaseURL, &http.Client{}), cooler.EndKeyCooling),
		Accounts:    api.NewAccounts(accts),
		Aliases:     api.NewAliases(st, rec, cooler.Snapshot),
		Keys:        api.NewKeys(st, rec),
		Batch:       rec.Batch,
		System:      api.NewSystem(sup),
		Names:       api.NewNames(st),
		Logs:        fd,
		Stats:       statsSrc,
		KeyUsage:    keyUsage,
		KeyCooling:  cooler.KeySnapshot,
		KeyFailures: cooler.KeyFailures,
		Costs:       api.NewCosts(st),
		Pricer:      pricer,
		Quota:       api.NewQuota(accts, qs),
		Surplus:     surplusWorker,
		CostRanker:  ranker,
		Available:   accts.Available,
		Tail:        liveTail,
		Audit:       st,
		Auth:        authSvc,
		Redact:      st.RedactSecretsOr,
		Log:         logger,
	})
	mgmtH := mgmt.Handler()
	mux.Handle("/api/", mgmtH)
	// /mcp serves the management tools; each tool call goes through mgmtH in process with the caller's token.
	mc, err := mcp.InProcess(mgmtH)
	if err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	mux.Handle("/mcp", mcp.Handler(mcp.New(mc), authSvc))
	// /v1 answers 503 until a Sync has completed, so a failed first pass never serves a stale front door; the
	// management API and health stay reachable meanwhile.
	px := proxy.New(upstream, st, logger)
	px.Ready = rec.Synced
	px.Picker = picker
	px.Cooler, px.MaxAliasDepth = cooler, rec.MaxDepth
	px.ChainHeaderTimeout = cfg.ChainHeaderTimeout
	px.StreamEarlyHeaders = cfg.StreamEarlyHeaders
	px.LookupAttempt = func(ctx context.Context, reqID string) (alias.Target, bool) {
		return lookupAttemptedMember(ctx, fd, reqID, attemptLookupTimeout, attemptLookupPoll)
	}
	px.Charges = surplusCharges
	px.Redact = st.RedactSecretsOr
	// The OAuth engine's members are served as "remora-oauth/<name>/<model>"; clients see "<name>/<model>".
	px.OnResponse(proxy.ServedByHook(cliproxyapi.UserRef))
	mux.Handle("/v1/", px)
	stopPprof, _, err := startPprof(ctx, cfg.PprofAddr, logger)
	if err != nil {
		return err
	}
	defer stopPprof()
	var drain requestDrain
	srv := newServer(ctx, cfg.Listen, drain.wrap(mux))
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Listen, err)
	}
	logger.Info("remora listening", "addr", ln.Addr().String())

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve http: %w", err)
	case <-ctx.Done():
	}
	drained := drain.begin()
	logger.Info("shutting down")
	dctx, cancel := context.WithTimeout(stopCtx, cfg.DrainTimeout)
	defer cancel()
	// Shutdown closes listeners first, so wait with nginx still able to reach the drain response.
	select {
	case <-drained:
	case <-dctx.Done():
	}
	if err := srv.Shutdown(dctx); err != nil {
		logger.Warn("requests still in flight after the drain; closing them", "err", err)
		_ = srv.Close()
	}
	return nil
}

// requestDrain tracks handlers admitted before shutdown. Reserving a slot and beginning the drain share a lock.
type requestDrain struct {
	mu     sync.Mutex
	active int
	done   chan struct{} // non-nil once draining
}

func (d *requestDrain) begin() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.done = make(chan struct{})
	if d.active == 0 {
		close(d.done)
	}
	return d.done
}

func (d *requestDrain) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		draining := d.done != nil
		if !draining {
			d.active++
		}
		d.mu.Unlock()
		if !draining {
			defer func() {
				d.mu.Lock()
				d.active--
				if d.active == 0 && d.done != nil {
					close(d.done)
				}
				d.mu.Unlock()
			}()
		} else if r.URL.Path == "/v1" || strings.HasPrefix(r.URL.Path, "/v1/") {
			// Don't wait for an unread upload before sending the drain response.
			w.Header().Set("Connection", "close")
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"type":"api_error","code":"draining","message":"remora is shutting down; retry shortly."}}`)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// selfMemoryLimit is the soft memory limit remora sets for itself: its share of the container's limit, or 0 when
// there is no limit or the operator set GOMEMLIMIT, which the runtime already applied.
func selfMemoryLimit(limit int64, getenv func(string) string) int64 {
	if limit <= 0 || getenv("GOMEMLIMIT") != "" {
		return 0
	}
	return int64(float64(limit) * supervise.MemoryShares.Self)
}

// newReconciler is serve's reconciler: the store, the front door and the speech adapter it registers.
func newReconciler(cfg config.Config, st *store.Store, engine reconcile.Engine, logger *slog.Logger, status ...api.StatusSource) *reconcile.Reconciler {
	r := &reconcile.Reconciler{
		Store:          st,
		Engine:         engine,
		Log:            logger,
		SonioxURL:      "http://" + cfg.SonioxAddr,
		SonioxDeadline: cfg.SonioxDeadline,
		SurplusBaseURL: cfg.SurplusBaseURL,
	}
	if len(status) > 0 {
		r.RestartCount = func() int {
			var total int
			for _, e := range status[0].Status() {
				total += e.Restarts
			}
			return total
		}
	}
	return r
}

// startSpeech serves the speech-to-text adapter on its loopback address and runs the sweeper of leftover upstream
// files and transcriptions. The returned stop shuts the listener down within the remaining stop budget and waits
// for the sweeper to end.
func startSpeech(ctx context.Context, cfg config.Config, st *store.Store, logger *slog.Logger) (stop func(context.Context), err error) {
	log := logger.With("component", "speech")
	srv := newServer(ctx, cfg.SonioxAddr, soniox.New(soniox.Config{
		BaseURL:      cfg.SonioxBaseURL,
		PollInterval: cfg.SonioxPollInterval,
		Deadline:     cfg.SonioxDeadline,
		Logger:       log,
	}))
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.SonioxAddr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", cfg.SonioxAddr, err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("speech adapter stopped", "err", err)
		}
	}()

	sweeper := &soniox.Sweeper{
		Client: soniox.NewClient(cfg.SonioxBaseURL, &http.Client{}),
		Keys: func(ctx context.Context) ([]string, error) {
			return st.ProviderKeysByKind(ctx, store.KindSoniox)
		},
		MaxAge: max(soniox.DefaultMaxAge, cfg.SonioxDeadline+sweepMargin),
		Logger: log,
	}
	sctx, scancel := context.WithCancel(ctx)
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		sweeper.Run(sctx, cfg.SonioxSweepInterval)
	}()

	return func(stopCtx context.Context) {
		scancel()
		<-swept
		dctx, cancel := context.WithTimeout(stopCtx, cfg.DrainTimeout)
		defer cancel()
		if err := srv.Shutdown(dctx); err != nil {
			log.Warn("speech adapter did not drain; closing it", "err", err)
			_ = srv.Close()
		}
		<-served
	}, nil
}

const (
	// coolingFeedBuffer is how many log rows the cooling subscription's channel holds.
	coolingFeedBuffer = 1024
	// coolingFeedBacklog is how many more rows the tail keeps for the cooling subscription before it drops it, so a
	// burst of failures waits for the cooler instead of being lost.
	coolingFeedBacklog = 64 * 1024
)

// runCooling feeds the front door's log rows to the cooler until ctx ends, subscribing again when a tail drops a
// subscription that fell behind. Error rows come from errTail for low latency; successful and rotated
// rows come from allTail, for the members' health and for failed keys on rotated successes.
func runCooling(ctx context.Context, cooler *cooling.Cooler, errTail, allTail *bifrost.Tail, fd *bifrost.Client, logger *slog.Logger) {
	for {
		errRows, cancelErr := errTail.Subscribe(ctx, coolingFeedBuffer, coolingFeedBacklog)
		allRows, cancelAll := allTail.Subscribe(ctx, coolingFeedBuffer, coolingFeedBacklog)
		rows := make(chan bifrost.Log, coolingFeedBuffer)
		fctx, fcancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer close(rows)
			for {
				var row bifrost.Log
				var ok bool
				select {
				case <-fctx.Done():
					return
				case row, ok = <-errRows:
					if !ok {
						return
					}
					if row.Status != "error" {
						continue
					}
				case row, ok = <-allRows:
					if !ok {
						return
					}
					if row.Status != "success" && (row.Status == "error" || row.NumberOfRetries <= 0) {
						continue
					}
				}
				select {
				case rows <- row:
				case <-fctx.Done():
					return
				}
			}
		}()
		err := cooler.Run(ctx, rows, fd.GetLog, 0)
		fcancel()
		cancelErr()
		cancelAll()
		<-done
		if ctx.Err() != nil {
			return
		}
		logger.Warn("cooling: log feed ended; subscribing again", "err", err)
	}
}

// passwordLogLevel is the level of the one-time admin password line: warn, raised to error when the configured
// level would hide a warning, so the only copy of the password is never filtered out.
func passwordLogLevel(ctx context.Context, logger *slog.Logger) slog.Level {
	if logger.Enabled(ctx, slog.LevelWarn) {
		return slog.LevelWarn
	}
	return slog.LevelError
}

// newServer is the public listener's server. It has no ReadTimeout or WriteTimeout: /v1 streams answers for as
// long as the upstream takes, and uploads may be large. ReadHeaderTimeout still bounds a slow client's headers.
func newServer(ctx context.Context, addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
}

// setSealer loads (or creates) the master key and gives the store its sealer.
func setSealer(st *store.Store, cfg config.Config) error {
	master, err := store.LoadMasterKey(cfg.DataDir, cfg.MasterKey)
	if err != nil {
		return err
	}
	sl, err := store.NewSealer(master)
	if err != nil {
		return err
	}
	st.SetSealer(sl)
	return nil
}

// frontDoorURL is the front door's loopback base URL.
func frontDoorURL(cfg config.Config) string {
	return "http://127.0.0.1:" + strconv.Itoa(cfg.Ports.Bifrost)
}

// accountsURL is the OAuth engine's loopback base URL.
func accountsURL(cfg config.Config) string {
	return "http://127.0.0.1:" + strconv.Itoa(cfg.Ports.CLIProxyAPI)
}

// withOAuth registers the OAuth engine behind the front door: its internal provider with clientKey, one routing
// rule per subscription provider, and the subscription provider names as reserved alias member providers.
func withOAuth(r *reconcile.Reconciler, cfg config.Config, clientKey string) {
	r.Internal = append(r.Internal, reconcile.OAuthProvider(clientKey, accountsURL(cfg)))
	r.InternalRules = reconcile.OAuthRules()
	r.Reserved = reconcile.OAuthReserved()
}

// managementTimeout bounds one management call. A reconcile pass holds the store's write lock, so a stuck engine
// must not hold it for long.
const managementTimeout = 30 * time.Second

const (
	// attemptLookupTimeout bounds inspecting the front door's request log for the in-flight/cancelled attempt
	// after a multi-member chain hits ChainHeaderTimeout. Covers one 1s batch-writer flush with margin.
	attemptLookupTimeout = 2 * time.Second
	attemptLookupPoll    = 200 * time.Millisecond
)

// lookupAttemptedMember inspects the front door's request log for reqID (sent as X-Request-Id, which becomes the
// primary row's id and each fallback row's parent_request_id) to find which member was being attempted when a
// chain header timeout fired. Only rows in "processing" or "cancelled" status are attributed; an already-errored
// primary row causes retries until the cancelled fallback flushes, and a miss returns false rather than blaming
// an innocent member.
func lookupAttemptedMember(ctx context.Context, logs bifrost.LogSource, reqID string, timeout, poll time.Duration) (alias.Target, bool) {
	if logs == nil || reqID == "" {
		return alias.Target{}, false
	}
	if timeout <= 0 {
		timeout = attemptLookupTimeout
	}
	if poll <= 0 {
		poll = attemptLookupPoll
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		target, found, retry := probeAttemptOnce(lctx, logs, reqID)
		if found || !retry {
			return target, found
		}
		timer := time.NewTimer(poll)
		select {
		case <-lctx.Done():
			timer.Stop()
			return alias.Target{}, false
		case <-timer.C:
		}
	}
}

func probeAttemptOnce(ctx context.Context, logs bifrost.LogSource, reqID string) (target alias.Target, found, retry bool) {
	page, err := logs.SearchLogs(ctx, bifrost.LogFilter{
		ParentRequestID: reqID,
		NoContent:       true,
		Limit:           50,
		SortBy:          "timestamp",
		Order:           "desc",
	})
	if err == nil && len(page.Logs) > 0 {
		var best bifrost.Log
		var hasBest bool
		for _, row := range page.Logs {
			if row.Provider == "" || row.Model == "" {
				continue
			}
			if row.Status != "processing" && row.Status != "cancelled" {
				continue
			}
			if !hasBest || row.FallbackIndex > best.FallbackIndex {
				best = row
				hasBest = true
			}
		}
		if hasBest {
			return reconcile.FromEngineTarget(best.Provider, best.Model), true, false
		}
		return alias.Target{}, false, true
	}

	row, gerr := logs.GetLog(ctx, reqID)
	if gerr == nil {
		if row.Provider != "" && row.Model != "" && (row.Status == "processing" || row.Status == "cancelled") {
			return reconcile.FromEngineTarget(row.Provider, row.Model), true, false
		}
		if row.Status == "error" {
			// Primary already failed; the timed-out attempt is a fallback whose row may still be flushing.
			return alias.Target{}, false, true
		}
		return alias.Target{}, false, false
	}
	if errors.Is(gerr, bifrost.ErrNotFound) {
		return alias.Target{}, false, true
	}
	return alias.Target{}, false, false
}

// frontDoor is the front door's management client. Its transport ignores proxy environment variables: the engine is
// on loopback.
func frontDoor(cfg config.Config, c supervise.Credentials) *bifrost.Client {
	return bifrost.New(frontDoorURL(cfg), c.BifrostAdminUser, c.BifrostAdminPassword, loopbackClient())
}

// accountsEngine is the OAuth engine's management client, on loopback like frontDoor.
func accountsEngine(cfg config.Config, c supervise.Credentials) *cliproxyapi.Client {
	return cliproxyapi.New(accountsURL(cfg), c.CLIProxyManagementSecret, loopbackClient())
}

// loopbackClient is an HTTP client for an engine's management API: it ignores proxy environment variables and
// bounds each call by managementTimeout.
func loopbackClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{Transport: tr, Timeout: managementTimeout}
}

// scrubWriter replaces engine names and keys in everything written through it.
type scrubWriter struct{ w io.Writer }

func (s scrubWriter) Write(p []byte) (int, error) {
	if _, err := s.w.Write(proxy.Scrub(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

const costSinceSetting = "cost_since"

// ensureCostSince persists the timestamp of the first start of the true-cost release if absent and returns it.
func ensureCostSince(ctx context.Context, st *store.Store, now func() time.Time) (time.Time, error) {
	if raw, ok, err := st.Setting(ctx, costSinceSetting); err != nil {
		return time.Time{}, err
	} else if ok && raw != "" {
		ts, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse %s %q: %w", costSinceSetting, raw, err)
		}
		return ts.UTC(), nil
	}
	ts := now().UTC()
	if err := st.SetSetting(ctx, costSinceSetting, ts.Format(time.RFC3339Nano)); err != nil {
		return time.Time{}, err
	}
	return ts, nil
}

type costSink struct {
	pricer *cost.Pricer
	store  *store.Store
}

func (c costSink) Price(row bifrost.Log) store.RequestCost {
	return c.pricer.Price(row)
}

func (c costSink) RequestCosts(ctx context.Context, ids []string) (map[string]store.RequestCost, error) {
	return c.store.RequestCosts(ctx, ids)
}

func (c costSink) RecordCosts(ctx context.Context, rows []store.RequestCost) error {
	return c.store.RecordCosts(ctx, rows)
}

func (c costSink) PruneRequestCost(ctx context.Context, before time.Time) error {
	return c.store.PruneRequestCost(ctx, before)
}

func surplusAccounts(ctx context.Context, st *store.Store) ([]surplus.Account, error) {
	var out []surplus.Account
	err := st.Read(ctx, func(tx *store.Tx) error {
		providers, err := tx.Providers(ctx)
		if err != nil {
			return err
		}
		keys, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		firstKey := make(map[string]store.ProviderKey)
		for _, k := range keys {
			if !k.Enabled || k.DisabledReason != "" {
				continue
			}
			if _, exists := firstKey[k.Provider]; !exists {
				firstKey[k.Provider] = k
			}
		}
		for _, p := range providers {
			if p.Kind != store.KindSurplus {
				continue
			}
			k, ok := firstKey[p.Name]
			if !ok {
				continue
			}
			out = append(out, surplus.Account{
				Provider: p.Name,
				KeyID:    k.ID,
				Secret:   k.Secret,
			})
		}
		return nil
	})
	return out, err
}

type surplusProviders struct {
	set atomic.Pointer[map[string]struct{}]
}

func (s *surplusProviders) refresh(ctx context.Context, st *store.Store) (bool, error) {
	next := make(map[string]struct{})
	err := st.Read(ctx, func(tx *store.Tx) error {
		provs, err := tx.Providers(ctx)
		if err != nil {
			return err
		}
		for _, p := range provs {
			if p.Kind == store.KindSurplus {
				next[p.Name] = struct{}{}
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	prev := s.set.Swap(&next)
	for name := range next {
		if prev == nil {
			return true, nil
		}
		if _, existed := (*prev)[name]; !existed {
			return true, nil
		}
	}
	return false, nil
}

func (s *surplusProviders) has(provider string) bool {
	cur := s.set.Load()
	if cur == nil {
		return false
	}
	_, ok := (*cur)[provider]
	return ok
}

type surplusMarketSource interface {
	Market(model string) (surplus.Quote, bool)
	IsReady() bool
	OnUpdate(fn func())
}

type surplusMarket struct {
	worker    surplusMarketSource
	providers *surplusProviders
}

func (m surplusMarket) Quote(provider, model string) (surplus.Quote, bool) {
	if m.worker == nil || m.providers == nil || !m.providers.has(provider) {
		return surplus.Quote{}, false
	}
	return m.worker.Market(model)
}

func (m surplusMarket) Ready() bool {
	return m.worker != nil && m.worker.IsReady()
}

func wireCostRanker(
	rec *reconcile.Reconciler,
	worker surplusMarketSource,
	providers *surplusProviders,
	tokens func(context.Context, time.Time) (map[string]stats.Mix, error),
) *costroute.Ranker {
	ranker := costroute.New(surplusMarket{worker: worker, providers: providers}, tokens, nil)
	rec.Rank = ranker.Order
	rec.RuleAliases = ranker.SetRuleAliases
	return ranker
}

func refreshInitialCostMix(ctx context.Context, ranker *costroute.Ranker, syncFn func(context.Context) error, logger *slog.Logger) {
	if err := ranker.RefreshMix(ctx); err != nil && ctx.Err() == nil {
		logger.Warn("initial cost mix refresh failed; using default", "err", err)
	}
	if err := syncFn(ctx); err != nil && ctx.Err() == nil {
		logger.Warn("reconcile after initial cost mix refresh failed; retrying on the timer", "err", err)
	}
}

func startCostSync(
	rctx context.Context,
	loops *sync.WaitGroup,
	ranker *costroute.Ranker,
	worker surplusMarketSource,
	syncFn func(context.Context) error,
	logger *slog.Logger,
) {
	marketUpdates := make(chan struct{}, 1) // coalesces market refreshes so OnUpdate never blocks the worker
	worker.OnUpdate(func() {
		select {
		case marketUpdates <- struct{}{}:
		default:
		}
	})
	loops.Go(func() {
		for {
			select {
			case <-rctx.Done():
				return
			case <-marketUpdates:
				if err := syncFn(rctx); err != nil && rctx.Err() == nil {
					logger.Warn("reconcile cost market update; retrying on the timer", "err", err)
				}
			}
		}
	})
	loops.Go(func() { ranker.Run(rctx, syncFn) })
}

func providerKeySecret(ctx context.Context, st *store.Store, keyID string) (string, error) {
	var secret string
	err := st.Read(ctx, func(tx *store.Tx) error {
		keys, err := tx.ProviderKeys(ctx)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if k.ID == keyID {
				secret = k.Secret
				return nil
			}
		}
		return store.ErrNotFound
	})
	return secret, err
}
