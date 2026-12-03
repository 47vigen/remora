package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/config"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/reconcile"
	"github.com/47vigen/remora/internal/reconcile/reconciletest"
	"github.com/47vigen/remora/internal/stats"
	"github.com/47vigen/remora/internal/store"
	"github.com/47vigen/remora/internal/supervise"
	"github.com/47vigen/remora/internal/surplus"
)

func TestPasswordLogLevelIsNeverFiltered(t *testing.T) {
	for _, lvl := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		logger := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: lvl}))
		got := passwordLogLevel(t.Context(), logger)
		if !logger.Enabled(t.Context(), got) {
			t.Errorf("configured %v: password logged at %v, which is filtered out", lvl, got)
		}
		if got < slog.LevelWarn {
			t.Errorf("configured %v: password logged at %v, want warn or higher", lvl, got)
		}
	}
}

// TestNewServer_NoWriteTimeout guards /v1 streams: a write or read timeout would cut a long answer or upload.
func TestNewServer_NoWriteTimeout(t *testing.T) {
	srv := newServer(context.Background(), ":0", http.NewServeMux())
	if srv.WriteTimeout != 0 || srv.ReadTimeout != 0 {
		t.Errorf("WriteTimeout = %v, ReadTimeout = %v, want 0", srv.WriteTimeout, srv.ReadTimeout)
	}
	if srv.ReadHeaderTimeout != readHeaderTimeout {
		t.Errorf("ReadHeaderTimeout = %v, want %v", srv.ReadHeaderTimeout, readHeaderTimeout)
	}
}

func TestNewServer_IdleTimeout(t *testing.T) {
	srv := newServer(context.Background(), ":0", http.NewServeMux())
	if srv.IdleTimeout != idleTimeout || idleTimeout != 120*time.Second {
		t.Errorf("IdleTimeout = %v, want 120s", srv.IdleTimeout)
	}
	if srv.ReadHeaderTimeout != readHeaderTimeout {
		t.Errorf("ReadHeaderTimeout = %v, want %v", srv.ReadHeaderTimeout, readHeaderTimeout)
	}
}

func TestDrainInFlightStream(t *testing.T) {
	var drain requestDrain
	finish := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	srv := httptest.NewServer(drain.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-finish:
			_, _ = io.WriteString(w, "data: last\n\n")
		case <-r.Context().Done():
		}
	})))
	defer srv.Close()
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := bufio.NewReader(resp.Body)
	if first, err := body.ReadString('\n'); err != nil || first != "data: first\n" {
		t.Fatalf("first event = %q, %v", first, err)
	}
	done := drain.begin()
	select {
	case <-done:
		t.Fatal("drained before the stream finished")
	default:
	}
	close(finish)
	if rest, err := io.ReadAll(body); err != nil || string(rest) != "\ndata: last\n\n" {
		t.Fatalf("remaining events = %q, %v", rest, err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("drain did not finish after the stream")
	}
}

func TestServeLoggerScrubs(t *testing.T) {
	var b bytes.Buffer
	newServeLogger(&b, slog.LevelInfo).Error("reconcile: sync", "err", errors.New("bifrost: status 500 (key sk-bf-abc)"))
	if out := b.String(); strings.Contains(strings.ToLower(out), "bifrost") || strings.Contains(out, "sk-bf-") {
		t.Fatalf("log = %s, want engine words and keys scrubbed", out)
	}
}

func TestWithOAuth(t *testing.T) {
	cfg := config.Config{Ports: config.Ports{CLIProxyAPI: 28317}}
	r := &reconcile.Reconciler{}
	withOAuth(r, cfg, "sk-test-oauth")
	if len(r.Internal) != 1 || r.Internal[0].Provider.Name != "remora-oauth" ||
		r.Internal[0].Provider.BaseURL != "http://127.0.0.1:28317" || r.Internal[0].Keys[0].Value != "sk-test-oauth" {
		t.Errorf("Internal = %+v", r.Internal)
	}
	if len(r.InternalRules) == 0 || len(r.Reserved) != len(r.InternalRules) || !slices.Contains(r.Reserved, "codex") {
		t.Errorf("InternalRules = %d, Reserved = %q", len(r.InternalRules), r.Reserved)
	}
}

func TestNewReconciler_SpeechAdapter(t *testing.T) {
	cfg, err := config.Load(func(k string) string {
		return map[string]string{
			"REMORA_PORT_SPEECH":           "19000",
			"REMORA_SONIOX_DEADLINE":       "1h",
			"REMORA_TEST_SURPLUS_BASE_URL": "http://127.0.0.1:8123/s/a",
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	r := newReconciler(cfg, nil, nil, slog.New(slog.DiscardHandler))
	if r.SonioxURL != "http://127.0.0.1:19000" || r.SonioxDeadline != time.Hour {
		t.Errorf("SonioxURL = %q, SonioxDeadline = %v", r.SonioxURL, r.SonioxDeadline)
	}
	if r.SurplusBaseURL != "http://127.0.0.1:8123/s/a" {
		t.Errorf("SurplusBaseURL = %q, want %q", r.SurplusBaseURL, "http://127.0.0.1:8123/s/a")
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestStartSpeech serves the adapter on its loopback port, answers in the OpenAI error shape, and stops cleanly.
func TestStartSpeech(t *testing.T) {
	port := strconv.Itoa(freePort(t))
	cfg, err := config.Load(func(k string) string {
		return map[string]string{
			"REMORA_PORT_SPEECH":           port,
			"REMORA_SONIOX_BASE_URL":       "http://127.0.0.1:1",
			"REMORA_SONIOX_SWEEP_INTERVAL": "1h",
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "remora.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	stop, err := startSpeech(t.Context(), cfg, st, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("startSpeech: %v", err)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+cfg.SonioxAddr+"/v1/audio/transcriptions", strings.NewReader("x"))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "text/plain")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("adapter not reachable: %v", err)
	}
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || body.Error.Message == "" {
		t.Errorf("status %d, error %q; want 400 with an OpenAI error", resp.StatusCode, body.Error.Message)
	}

	done := make(chan struct{})
	go func() { stop(t.Context()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return")
	}
	if c, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "tcp", cfg.SonioxAddr); err == nil {
		_ = c.Close()
		t.Error("adapter still listening after stop")
	}
}

func TestSelfMemoryLimit(t *testing.T) {
	cases := []struct {
		name  string
		limit int64
		env   string
		want  int64
	}{
		{"a limit and no GOMEMLIMIT", 4 << 30, "", int64(float64(4<<30) * supervise.MemoryShares.Self)},
		{"no limit", 0, "", 0},
		{"the operator set GOMEMLIMIT", 4 << 30, "1GiB", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := selfMemoryLimit(c.limit, func(string) string { return c.env }); got != c.want {
				t.Errorf("selfMemoryLimit = %d, want %d", got, c.want)
			}
		})
	}
}

func TestServeSetsCostSinceOnce(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "remora.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t1 := time.Date(2026, 12, 3, 10, 0, 0, 123456789, time.UTC)
	t2 := t1.Add(24 * time.Hour)

	got1, err := ensureCostSince(ctx, st, func() time.Time { return t1 })
	if err != nil {
		t.Fatalf("first ensureCostSince: %v", err)
	}
	if !got1.Equal(t1) {
		t.Fatalf("first cost_since = %v, want %v", got1, t1)
	}

	raw, ok, err := st.Setting(ctx, "cost_since")
	if err != nil || !ok {
		t.Fatalf("Setting(cost_since) = (%q, %v, %v), want stored value", raw, ok, err)
	}

	got2, err := ensureCostSince(ctx, st, func() time.Time { return t2 })
	if err != nil {
		t.Fatalf("second ensureCostSince: %v", err)
	}
	if !got2.Equal(t1) {
		t.Fatalf("second cost_since = %v, want original %v (must not overwrite)", got2, t1)
	}
	raw2, _, err := st.Setting(ctx, "cost_since")
	if err != nil || raw2 != raw {
		t.Fatalf("stored cost_since changed from %q to %q (err=%v)", raw, raw2, err)
	}
}

func TestSurplusAccounts(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "remora.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sl, err := store.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	st.SetSealer(sl)

	err = st.Write(ctx, func(tx *store.Tx) error {
		if err := tx.PutProvider(ctx, store.Provider{Name: "up-a", Kind: store.KindOpenAICompatible, BaseURL: "https://example.invalid/v1"}); err != nil {
			return err
		}
		if err := tx.PutProviderKey(ctx, store.ProviderKey{ID: "k-up", Provider: "up-a", Name: "main", Secret: "sk-up", Enabled: true}); err != nil {
			return err
		}
		if err := tx.PutProvider(ctx, store.Provider{Name: "sp-disabled", Kind: store.KindSurplus}); err != nil {
			return err
		}
		if err := tx.PutProviderKey(ctx, store.ProviderKey{ID: "k-dis", Provider: "sp-disabled", Name: "main", Secret: "sk-dis", Enabled: false}); err != nil {
			return err
		}
		if err := tx.PutProvider(ctx, store.Provider{Name: "sp-main", Kind: store.KindSurplus}); err != nil {
			return err
		}
		if err := tx.PutProviderKey(ctx, store.ProviderKey{ID: "k-1", Provider: "sp-main", Name: "alpha", Secret: "sk-alpha", Enabled: false}); err != nil {
			return err
		}
		if err := tx.PutProviderKey(ctx, store.ProviderKey{ID: "k-2", Provider: "sp-main", Name: "beta", Secret: "sk-beta", Enabled: true, DisabledReason: "401 credential rejected"}); err != nil {
			return err
		}
		return tx.PutProviderKey(ctx, store.ProviderKey{ID: "k-3", Provider: "sp-main", Name: "gamma", Secret: "sk-gamma", Enabled: true})
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := surplusAccounts(ctx, st)
	if err != nil {
		t.Fatalf("surplusAccounts: %v", err)
	}
	want := []surplus.Account{{Provider: "sp-main", KeyID: "k-3", Secret: "sk-gamma"}}
	if !slices.Equal(got, want) {
		t.Fatalf("surplusAccounts = %+v, want %+v", got, want)
	}
}

type fakeSurplusMarketSource struct {
	mu       sync.RWMutex
	ready    bool
	quotes   map[string]surplus.Quote
	onUpdate []func()
}

func (f *fakeSurplusMarketSource) Market(model string) (surplus.Quote, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	q, ok := f.quotes[model]
	return q, ok
}

func (f *fakeSurplusMarketSource) IsReady() bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.ready
}

func (f *fakeSurplusMarketSource) OnUpdate(fn func()) {
	f.mu.Lock()
	f.onUpdate = append(f.onUpdate, fn)
	f.mu.Unlock()
}

func (f *fakeSurplusMarketSource) update(quotes map[string]surplus.Quote) {
	f.mu.Lock()
	f.ready = true
	f.quotes = quotes
	cbs := slices.Clone(f.onUpdate)
	f.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func TestServeWiresCostRanker(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "remora.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sl, err := store.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	st.SetSealer(sl)

	err = st.Write(ctx, func(tx *store.Tx) error {
		if err := tx.PutProvider(ctx, store.Provider{Name: "sp-a", Kind: store.KindSurplus}); err != nil {
			return err
		}
		if err := tx.PutProviderKey(ctx, store.ProviderKey{ID: "k-sp", Provider: "sp-a", Name: "main", Secret: "sk-sp", Enabled: true}); err != nil {
			return err
		}
		if err := tx.PutProvider(ctx, store.Provider{Name: "up-b", Kind: store.KindOpenAICompatible, BaseURL: "http://127.0.0.1:8124/v1"}); err != nil {
			return err
		}
		if err := tx.PutProviderKey(ctx, store.ProviderKey{ID: "k-up", Provider: "up-b", Name: "main", Secret: "sk-up", Enabled: true}); err != nil {
			return err
		}
		return tx.PutAlias(ctx, alias.Alias{
			Name:     "chat",
			Kind:     alias.KindChat,
			Strategy: alias.StrategyCost,
			Members: []alias.Member{
				{Ref: "sp-a/alpha"},
				{Ref: "sp-a/beta"},
				{Ref: "up-b/beta"},
			},
		})
	})
	if err != nil {
		t.Fatal(err)
	}

	var surplusSet surplusProviders
	if _, err := surplusSet.refresh(ctx, st); err != nil {
		t.Fatal(err)
	}

	eng := reconciletest.New()
	rec := &reconcile.Reconciler{
		Store:          st,
		Engine:         eng,
		Log:            slog.New(slog.DiscardHandler),
		SurplusBaseURL: "http://127.0.0.1:8125",
	}
	published := make(chan map[string]alias.Chain, 8)
	rec.Publish = func(chains map[string]alias.Chain) {
		published <- chains
	}

	inAlpha, outAlpha := int64(100), int64(1000)
	inBeta, outBeta := int64(500), int64(400)
	market := &fakeSurplusMarketSource{
		ready: true,
		quotes: map[string]surplus.Quote{
			// Default 3:1 mix: alpha = 0.75*100 + 0.25*1000 = 325; beta = 0.75*500 + 0.25*400 = 475.
			// Learned 0:1 mix (100% output): alpha = 1000; beta = 400.
			"alpha": {Input: &inAlpha, Output: &outAlpha, HealthySellers: 2},
			"beta":  {Input: &inBeta, Output: &outBeta, HealthySellers: 2},
		},
	}
	tokens := func(context.Context, time.Time) (map[string]stats.Mix, error) {
		rules, err := eng.ListRoutingRules(ctx)
		if err != nil {
			return nil, err
		}
		out := make(map[string]stats.Mix, len(rules))
		for _, r := range rules {
			out[r.ID] = stats.Mix{Requests: 100, Input: 0, Output: 1000, CacheRead: 0}
		}
		return out, nil
	}

	ranker := wireCostRanker(rec, market, &surplusSet, tokens)
	if rec.Rank == nil || rec.RuleAliases == nil {
		t.Fatalf("rec.Rank = %v, rec.RuleAliases = %v; both must be set before SyncAll", rec.Rank != nil, rec.RuleAliases != nil)
	}

	if err := rec.SyncAll(ctx); err != nil {
		t.Fatalf("SyncAll: %v", err)
	}
	// First pass used the default 3:1 mix: sp-a/alpha (325) before sp-a/beta (475); non-Surplus up-b/beta is unpriced (-1).
	chains1 := <-published
	if got := chains1["chat"].Members; !slices.Equal(got, []string{"sp-a/alpha", "sp-a/beta", "up-b/beta"}) {
		t.Fatalf("SyncAll members = %v, want [sp-a/alpha sp-a/beta up-b/beta]", got)
	}
	if got := chains1["chat"].Prices; !slices.Equal(got, []int64{325, 475, -1}) {
		t.Fatalf("SyncAll prices = %v, want [325 475 -1]", got)
	}

	// RefreshMix uses the rule aliases published by SyncAll and Sync recompiles in learned-mix order.
	refreshInitialCostMix(ctx, ranker, rec.Sync, slog.New(slog.DiscardHandler))
	chains2 := <-published
	if got := chains2["chat"].Members; !slices.Equal(got, []string{"sp-a/beta", "sp-a/alpha", "up-b/beta"}) {
		t.Fatalf("post-RefreshMix members = %v, want [sp-a/beta sp-a/alpha up-b/beta]", got)
	}
	if got := chains2["chat"].Prices; !slices.Equal(got, []int64{400, 1000, -1}) {
		t.Fatalf("post-RefreshMix prices = %v, want [400 1000 -1]", got)
	}

	// Market OnUpdate triggers a Sync without blocking the worker.
	rctx, rcancel := context.WithCancel(ctx)
	var loops sync.WaitGroup
	startCostSync(rctx, &loops, ranker, market, rec.Sync, slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		rcancel()
		loops.Wait()
	})

	newInAlpha, newOutAlpha := int64(50), int64(50)
	market.update(map[string]surplus.Quote{
		"alpha": {Input: &newInAlpha, Output: &newOutAlpha, HealthySellers: 2},
		"beta":  {Input: &inBeta, Output: &outBeta, HealthySellers: 2},
	})

	select {
	case chains3 := <-published:
		if got := chains3["chat"].Members; !slices.Equal(got, []string{"sp-a/alpha", "sp-a/beta", "up-b/beta"}) {
			t.Fatalf("OnUpdate members = %v, want [sp-a/alpha sp-a/beta up-b/beta]", got)
		}
		if got := chains3["chat"].Prices; !slices.Equal(got, []int64{50, 400, -1}) {
			t.Fatalf("OnUpdate prices = %v, want [50 400 -1]", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("market OnUpdate did not trigger rec.Sync")
	}
}

type fakeAttemptLogs struct {
	mu       sync.Mutex
	searches int
	searchFn func(call int, f bifrost.LogFilter) (bifrost.LogPage, error)
	getFn    func(id string) (bifrost.Log, error)
}

func (f *fakeAttemptLogs) SearchLogs(_ context.Context, filter bifrost.LogFilter) (bifrost.LogPage, error) {
	f.mu.Lock()
	f.searches++
	call := f.searches
	fn := f.searchFn
	f.mu.Unlock()
	if fn == nil {
		return bifrost.LogPage{}, nil
	}
	return fn(call, filter)
}

func (f *fakeAttemptLogs) GetLog(_ context.Context, id string) (bifrost.Log, error) {
	if f.getFn == nil {
		return bifrost.Log{}, bifrost.ErrNotFound
	}
	return f.getFn(id)
}

func TestLookupAttemptedMember(t *testing.T) {
	t.Run("fallback_cancelled_oauth_mapped", func(t *testing.T) {
		parent := "req-1"
		logs := &fakeAttemptLogs{
			searchFn: func(_ int, f bifrost.LogFilter) (bifrost.LogPage, error) {
				if f.ParentRequestID != parent {
					t.Errorf("ParentRequestID = %q, want %q", f.ParentRequestID, parent)
				}
				return bifrost.LogPage{Logs: []bifrost.Log{
					{ID: "fb-1", ParentRequestID: &parent, FallbackIndex: 1, Provider: "up-b", Model: "m1", Status: "error"},
					{ID: "fb-2", ParentRequestID: &parent, FallbackIndex: 2, Provider: bifrost.OAuthProvider, Model: "codex/gpt-5", Status: "cancelled"},
				}}, nil
			},
			getFn: func(string) (bifrost.Log, error) {
				return bifrost.Log{ID: parent, Provider: "up-a", Model: "m1", Status: "error"}, nil
			},
		}
		got, ok := lookupAttemptedMember(t.Context(), logs, parent, 50*time.Millisecond, 5*time.Millisecond)
		want := alias.Target{Provider: "codex", Model: "gpt-5"}
		if !ok || got != want {
			t.Fatalf("lookupAttemptedMember = (%+v, %v), want (%+v, true)", got, ok, want)
		}
	})

	t.Run("primary_processing_returned", func(t *testing.T) {
		logs := &fakeAttemptLogs{
			getFn: func(id string) (bifrost.Log, error) {
				return bifrost.Log{ID: id, Provider: "up-a", Model: "m1", Status: "processing"}, nil
			},
		}
		got, ok := lookupAttemptedMember(t.Context(), logs, "req-2", 50*time.Millisecond, 5*time.Millisecond)
		want := alias.Target{Provider: "up-a", Model: "m1"}
		if !ok || got != want {
			t.Fatalf("lookupAttemptedMember = (%+v, %v), want (%+v, true)", got, ok, want)
		}
	})

	t.Run("retries_until_cancelled_fallback_flushes", func(t *testing.T) {
		parent := "req-3"
		logs := &fakeAttemptLogs{
			searchFn: func(call int, _ bifrost.LogFilter) (bifrost.LogPage, error) {
				if call < 2 {
					return bifrost.LogPage{}, nil
				}
				return bifrost.LogPage{Logs: []bifrost.Log{
					{ID: "fb-1", ParentRequestID: &parent, FallbackIndex: 1, Provider: "up-b", Model: "m1", Status: "cancelled"},
				}}, nil
			},
			getFn: func(id string) (bifrost.Log, error) {
				return bifrost.Log{ID: id, Provider: "up-a", Model: "m1", Status: "error"}, nil
			},
		}
		got, ok := lookupAttemptedMember(t.Context(), logs, parent, 200*time.Millisecond, 5*time.Millisecond)
		want := alias.Target{Provider: "up-b", Model: "m1"}
		if !ok || got != want {
			t.Fatalf("lookupAttemptedMember = (%+v, %v), want (%+v, true)", got, ok, want)
		}
	})

	t.Run("errored_primary_without_fallback_returns_miss", func(t *testing.T) {
		logs := &fakeAttemptLogs{
			getFn: func(id string) (bifrost.Log, error) {
				return bifrost.Log{ID: id, Provider: "up-a", Model: "m1", Status: "error"}, nil
			},
		}
		if got, ok := lookupAttemptedMember(t.Context(), logs, "req-4", 25*time.Millisecond, 5*time.Millisecond); ok {
			t.Fatalf("lookupAttemptedMember = (%+v, true), want miss when only primary errored", got)
		}
	})
}
