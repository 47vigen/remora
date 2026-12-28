package reconcile

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/cooling"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/reconcile/reconciletest"
	"github.com/47vigen/remora/internal/store"
	"github.com/47vigen/remora/internal/surplus"
)

// syncBuffer is a bytes.Buffer safe for a logger and a test reading it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type harness struct {
	st  *store.Store
	eng *reconciletest.Engine
	rec *Reconciler
	log *syncBuffer
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "remora.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sl, err := store.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	st.SetSealer(sl)
	h := &harness{st: st, eng: reconciletest.New(), log: &syncBuffer{}}
	h.rec = &Reconciler{Store: st, Engine: h.eng, Log: slog.New(slog.NewTextHandler(h.log, nil))}
	return h
}

// write changes the store directly, without reconciling.
func (h *harness) write(t *testing.T, fn func(ctx context.Context, tx *store.Tx) error) {
	t.Helper()
	ctx := context.Background()
	if err := h.st.Write(ctx, func(tx *store.Tx) error { return fn(ctx, tx) }); err != nil {
		t.Fatalf("store.Write: %v", err)
	}
}

func (h *harness) sync(t *testing.T) {
	t.Helper()
	if err := h.rec.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
}

func custom(name string) store.Provider {
	return store.Provider{Name: name, Kind: store.KindOpenAICompatible, BaseURL: "http://" + name + ".test/v1"}
}

func members(refs ...string) []alias.Member {
	out := make([]alias.Member, 0, len(refs))
	for _, r := range refs {
		out = append(out, alias.Member{Ref: r})
	}
	return out
}

func chat(name string, refs ...string) alias.Alias {
	return alias.Alias{Name: name, Kind: alias.KindChat, Members: members(refs...)}
}

// putAll returns a store change that writes providers (each with one key "<name>-key"), and aliases.
func putAll(providers []store.Provider, aliases ...alias.Alias) func(ctx context.Context, tx *store.Tx) error {
	return func(ctx context.Context, tx *store.Tx) error {
		for _, p := range providers {
			if err := tx.PutProvider(ctx, p); err != nil {
				return err
			}
			if err := tx.PutProviderKey(ctx, store.ProviderKey{
				ID: p.Name + "-key", Provider: p.Name, Name: "main", Secret: "test-secret-" + p.Name, Enabled: true,
			}); err != nil {
				return err
			}
		}
		for _, a := range aliases {
			if err := tx.PutAlias(ctx, a); err != nil {
				return err
			}
		}
		return nil
	}
}

const c1Value = "sk-test-client-one"

// base seeds up-a and up-b (one key each), client key c1 allowed "*", and alias fast [up-a/m1, up-b/m1]. It
// returns c1's id.
func (h *harness) base(t *testing.T) string {
	t.Helper()
	var id string
	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		if err := putAll([]store.Provider{custom("up-a"), custom("up-b")}, chat("fast", "up-a/m1", "up-b/m1"))(ctx, tx); err != nil {
			return err
		}
		k, err := tx.PutClientKey(ctx, store.ClientKey{Name: "c1", Allow: []string{"*"}, Enabled: true}, c1Value)
		id = k.ID
		return err
	})
	return id
}

func ops(calls []reconciletest.Call) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Op+" "+c.Name)
	}
	return out
}

func TestSync_CreatesEverything(t *testing.T) {
	h := newHarness(t)
	c1 := h.base(t)
	h.sync(t)
	ctx := context.Background()

	for _, name := range []string{"up-a", "up-b"} {
		p, ok := h.eng.Provider(name)
		if !ok {
			t.Fatalf("provider %s missing", name)
		}
		if p.BaseType != "openai" || p.BaseURL != "http://"+name+".test" {
			t.Errorf("provider %s = %+v", name, p)
		}
	}
	k, ok := h.eng.Key("up-a", "up-a-key")
	if !ok {
		t.Fatal("key up-a-key missing under up-a")
	}
	if k.Name != "up-a-key" || k.Value != "test-secret-up-a" || !k.Enabled {
		t.Errorf("key = %+v, want name = id, the secret, enabled", k)
	}

	vk, ok := h.eng.VK(VirtualKeyName(c1))
	if !ok || !vk.Active {
		t.Fatalf("virtual key %s = %+v, %v", VirtualKeyName(c1), vk, ok)
	}
	ck, err := h.st.ClientKeyByValue(ctx, c1Value)
	if err != nil {
		t.Fatal(err)
	}
	if ck.VKID != vk.ID || ck.VKValue != vk.Value {
		t.Errorf("stored VK = %q %q, engine %q %q", ck.VKID, ck.VKValue, vk.ID, vk.Value)
	}

	rules := h.eng.RulesNamed("remora:alias:fast")
	if len(rules) != 1 {
		t.Fatalf("rules = %+v", rules)
	}
	r := rules[0]
	if r.CEL != RuleCEL("fast") || r.Target != (bifrost.Route{Provider: "up-a", Model: "m1"}) ||
		!reflect.DeepEqual(r.Fallbacks, []bifrost.Route{{Provider: "up-b", Model: "m1"}}) {
		t.Errorf("rule = %+v", r)
	}
	ids, err := h.st.AliasRuleIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ids["fast"] != r.ID {
		t.Errorf("AliasRuleIDs[fast] = %q, want %q", ids["fast"], r.ID)
	}

	// Order: providers, then keys, then virtual keys, then rules.
	got := ops(h.eng.Mutations())
	want := []string{
		"CreateProvider up-a", "CreateProvider up-b", "CreateKey up-a-key", "CreateKey up-b-key",
		"CreateVirtualKey " + VirtualKeyName(c1), "CreateRoutingRule remora:alias:fast",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
}

func TestSync_Idempotent(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	h.eng.Mutations()
	h.sync(t)
	if got := h.eng.Mutations(); len(got) != 0 {
		t.Errorf("second Sync made calls %q", ops(got))
	}
}

const driftedBaseURL = "http://drifted.test"

func driftProvider(t *testing.T, h *harness) {
	t.Helper()
	p, ok := h.eng.Provider("up-a")
	if !ok {
		t.Fatal("up-a missing before engine edit")
	}
	p.BaseURL = driftedBaseURL
	if err := h.eng.UpdateProvider(t.Context(), p); err != nil {
		t.Fatal(err)
	}
}

func wantBaseURL(t *testing.T, h *harness, want string) {
	t.Helper()
	if p, _ := h.eng.Provider("up-a"); p.BaseURL != want {
		t.Fatalf("engine base URL = %q, want %q", p.BaseURL, want)
	}
}

func TestForceAllAfterRestart(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	restarts := 0
	h.rec.RestartCount = func() int { return restarts }
	h.sync(t)
	driftProvider(t, h)

	h.sync(t)
	wantBaseURL(t, h, driftedBaseURL)

	restarts++
	h.eng.FailOnce("UpdateProvider")
	if err := h.rec.Sync(t.Context()); err == nil {
		t.Fatal("restart sync with a failing engine: want an error")
	}
	wantBaseURL(t, h, driftedBaseURL)

	h.sync(t)
	wantBaseURL(t, h, "http://up-a.test")

	driftProvider(t, h)
	h.sync(t)
	wantBaseURL(t, h, driftedBaseURL)
}

func TestForceAllFirstPass(t *testing.T) {
	h := newHarness(t)
	c1 := h.base(t)
	h.sync(t)
	driftProvider(t, h)
	h.eng.Mutations()

	// A new process sees the same engine objects and stored MACs.
	h.rec = &Reconciler{Store: h.st, Engine: h.eng}
	h.sync(t)
	wantBaseURL(t, h, "http://up-a.test")
	want := []string{
		"UpdateProvider up-a", "UpdateProvider up-b", "UpdateKey up-a-key", "UpdateKey up-b-key",
		"UpdateVirtualKey " + VirtualKeyName(c1), "UpdateRoutingRule remora:alias:fast",
	}
	if got := ops(h.eng.Mutations()); !slices.Equal(got, want) {
		t.Errorf("first pass calls = %q, want %q", got, want)
	}
}

func TestForceAllHourly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.base(t)
		h.sync(t)
		driftProvider(t, h)

		time.Sleep(59 * time.Minute)
		h.sync(t)
		wantBaseURL(t, h, driftedBaseURL)

		time.Sleep(time.Minute)
		h.sync(t)
		wantBaseURL(t, h, "http://up-a.test")
	})
}

type hookedEngine struct {
	Engine
	beforeListProviders func(context.Context) error
	beforeCreateRule    func(context.Context, bifrost.RoutingRule) error
}

func (e hookedEngine) ListProviders(ctx context.Context) ([]bifrost.Provider, error) {
	if e.beforeListProviders != nil {
		if err := e.beforeListProviders(ctx); err != nil {
			return nil, err
		}
	}
	return e.Engine.ListProviders(ctx)
}

func (e hookedEngine) CreateRoutingRule(ctx context.Context, r bifrost.RoutingRule) (bifrost.RoutingRule, error) {
	if e.beforeCreateRule != nil {
		if err := e.beforeCreateRule(ctx, r); err != nil {
			return bifrost.RoutingRule{}, err
		}
	}
	return e.Engine.CreateRoutingRule(ctx, r)
}

func TestSync_SlowEngineDoesNotBlockStoreWrites(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	now := time.Now()
	a, err := h.st.CreateAccount(ctx, store.Account{Provider: "subscription", Credential: "test-account"})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	passes := 0
	h.rec.Engine = hookedEngine{Engine: h.eng, beforeListProviders: func(context.Context) error {
		passes++
		if passes == 1 {
			close(started)
			time.Sleep(5 * time.Second)
		}
		return nil
	}}
	done := make(chan error, 1)
	go func() { done <- h.rec.Sync(ctx) }()
	<-started
	writeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for _, fn := range []func() error{
		func() error { return h.st.CreateSession(writeCtx, []byte{1}, now.Add(time.Hour)) },
		func() error {
			return h.st.PutAccountQuota(writeCtx, store.AccountQuota{AccountID: a.ID, CheckedAt: now})
		},
		func() error {
			return h.st.CreateAPIToken(writeCtx, store.APIToken{ID: "test", Name: "test", Hash: []byte{2}, CreatedAt: now})
		},
		func() error { return h.st.TouchAPIToken(writeCtx, "test", now) },
		func() error {
			return h.st.SaveCooling(writeCtx, []cooling.Cooling{
				{Target: alias.Target{Provider: "up-a", Model: "m1"}, Until: now.Add(time.Minute)},
			})
		},
	} {
		if err := fn(); err != nil {
			t.Errorf("write during engine call: %v", err)
		}
	}
	if err := writeCtx.Err(); err != nil {
		t.Errorf("writes did not finish within one second: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if passes != 1 {
		t.Errorf("non-input writes invalidated the pass: ran %d passes, want 1", passes)
	}
}

func TestSync_DiscardsMACsOnGenerationChange(t *testing.T) {
	h := newHarness(t)
	p := custom("up-a")
	h.write(t, putAll([]store.Provider{p}))
	h.sync(t)
	mac := func(ctx context.Context) (string, error) {
		var got string
		err := h.st.DB().QueryRowContext(ctx, "SELECT mac FROM engine_sync WHERE object = 'provider:up-a'").Scan(&got)
		return got, err
	}
	before, err := mac(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	changed := p
	changed.BaseURL = "http://up-a.test/v2"
	h.write(t, putAll([]store.Provider{changed}))
	h.eng.Mutations()
	lists := 0
	h.rec.Engine = hookedEngine{Engine: h.eng, beforeListProviders: func(ctx context.Context) error {
		lists++
		switch lists {
		case 1:
			writeCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			return h.st.Write(writeCtx, func(tx *store.Tx) error { return tx.PutProvider(writeCtx, p) })
		case 2:
			got, err := mac(ctx)
			if err != nil {
				return err
			}
			if got != before {
				t.Error("stale MAC was committed before retry")
			}
		}
		return nil
	}}
	h.sync(t)
	wantBaseURL(t, h, "http://up-a.test")
	if got := ops(h.eng.Mutations()); !slices.Equal(got, []string{"UpdateProvider up-a", "UpdateProvider up-a"}) {
		t.Errorf("mutations = %v, want a push for each of the two passes", got)
	}
	if lists != 2 {
		t.Errorf("passes = %d, want 2", lists)
	}
}

func TestChange_RefusalRestoresStoreAndEngine(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	refused := errors.New("refused")
	h.rec.Engine = hookedEngine{Engine: h.eng, beforeCreateRule: func(ctx context.Context, _ bifrost.RoutingRule) error {
		writeCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := h.st.CreateSession(writeCtx, []byte{1}, time.Now().Add(time.Hour)); err != nil {
			return err
		}
		return refused
	}}
	changed := custom("up-a")
	changed.BaseURL = "http://up-a.test/v2"
	err := h.rec.Change(t.Context(), putAll([]store.Provider{changed}, chat("new", "up-a/m2")))
	if !errors.Is(err, refused) {
		t.Errorf("Change = %v, want the engine refusal", err)
	}
	var baseURL string
	if err := h.st.DB().QueryRowContext(t.Context(), "SELECT base_url FROM providers WHERE name = 'up-a'").Scan(&baseURL); err != nil || baseURL != "http://up-a.test/v1" {
		t.Fatal("provider change was not rolled back")
	}
	as, err := h.st.Aliases(t.Context())
	if err != nil || len(as) != 1 || as["fast"].Name == "" {
		t.Fatal("alias change was not rolled back")
	}
	if _, err := h.st.SessionExpiry(t.Context(), []byte{1}); err != nil {
		t.Errorf("rollback lost the concurrent session: %v", err)
	}
	wantBaseURL(t, h, "http://up-a.test")
	if !h.rec.Synced() {
		t.Error("not Synced after recovery")
	}
}

func TestBatch_SecondEngineRefusalRollsBackBothChanges(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	refused := errors.New("refused")
	h.rec.Engine = hookedEngine{Engine: h.eng, beforeCreateRule: func(ctx context.Context, r bifrost.RoutingRule) error {
		if r.Name != RuleName("second") {
			return nil
		}
		if len(h.eng.RulesNamed(RuleName("first"))) != 1 {
			t.Error("the first engine change did not precede the refusal")
		}
		// Write another reconcile input while the batch is in flight; compensation must not undo it.
		writeCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := h.st.CreateAccount(writeCtx, store.Account{Provider: "subscription", Credential: "test-account"}); err != nil {
			return err
		}
		return refused
	}}
	err := h.rec.Batch(t.Context(), func(ctx context.Context) error {
		if err := h.rec.Change(ctx, putAll(nil, chat("first", "up-a/m2"))); err != nil {
			return err
		}
		return h.rec.Change(ctx, putAll(nil, chat("second", "up-b/m2")))
	})
	if !errors.Is(err, refused) {
		t.Errorf("Batch = %v, want the engine refusal", err)
	}
	as, err := h.st.Aliases(t.Context())
	if err != nil || len(as) != 1 || as["fast"].Name == "" {
		t.Fatal("batch changes were not rolled back")
	}
	for _, name := range []string{"first", "second"} {
		if len(h.eng.RulesNamed(RuleName(name))) != 0 {
			t.Errorf("engine retained rule %s", name)
		}
	}
	if rows, err := h.st.Accounts(t.Context()); err != nil || len(rows) != 1 {
		t.Errorf("rollback lost the concurrent account: %v", err)
	}
}

func TestSync_StoreWins(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.eng.SeedProvider(bifrost.Provider{Name: "stray", BaseType: "openai", BaseURL: "http://stray.test"},
		bifrost.Key{ID: "stray-key", Name: "stray-key", Value: "x", Enabled: true})
	h.eng.SeedProvider(bifrost.Provider{Name: "up-a", BaseType: "openai"},
		bifrost.Key{ID: "manual-key", Name: "manual-key", Value: "x", Enabled: true})
	h.eng.SeedVirtualKey("manual")
	h.eng.SeedRule(bifrost.RoutingRule{Name: "hand-made", CEL: "true", Target: bifrost.Route{Provider: "up-a"}})
	h.rec.Internal = []InternalProvider{{
		Provider: bifrost.Provider{Name: "internal-x", BaseType: "openai", BaseURL: "http://internal.test"},
		Keys:     []bifrost.Key{{ID: "internal-x-key", Name: "internal-x-key", Value: "internal-secret", Enabled: true}},
	}}
	h.sync(t)

	if _, ok := h.eng.Provider("stray"); ok {
		t.Error("provider stray kept")
	}
	if _, ok := h.eng.Key("up-a", "manual-key"); ok {
		t.Error("unknown key manual-key under up-a kept")
	}
	if _, ok := h.eng.VK("manual"); ok {
		t.Error("virtual key manual kept")
	}
	if r := h.eng.RulesNamed("hand-made"); len(r) != 0 {
		t.Error("rule hand-made kept")
	}
	if _, ok := h.eng.Provider("internal-x"); !ok {
		t.Error("internal provider missing")
	}
	if k, ok := h.eng.Key("internal-x", "internal-x-key"); !ok || k.Value != "internal-secret" {
		t.Errorf("internal key = %+v, %v", k, ok)
	}
	// up-a existed in the engine and was not created again; it was updated to the store's state.
	if p, _ := h.eng.Provider("up-a"); p.BaseURL != "http://up-a.test" {
		t.Errorf("up-a = %+v", p)
	}
}

func TestSync_KeepsOAuthObjects(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.eng.SeedProvider(bifrost.Provider{Name: bifrost.OAuthProvider, BaseType: "openai", BaseURL: "http://oauth.test"})
	h.eng.SeedRule(bifrost.RoutingRule{Name: "remora-oauth-codex", CEL: "true", Target: bifrost.Route{Provider: bifrost.OAuthProvider}, Priority: 1})
	h.eng.SeedRule(bifrost.RoutingRule{Name: "remora-oauth-grok", CEL: "true", Target: bifrost.Route{Provider: bifrost.OAuthProvider}, Priority: 2})
	h.rec.InternalRules = []bifrost.RoutingRule{{
		Name: "remora-oauth-x", CEL: `model.startsWith("x/")`, Target: bifrost.Route{Provider: bifrost.OAuthProvider},
	}}
	h.sync(t)

	for _, c := range h.eng.Mutations() {
		if strings.HasPrefix(c.Op, "Delete") {
			t.Errorf("unexpected %s %s", c.Op, c.Name)
		}
	}
	if _, ok := h.eng.Provider(bifrost.OAuthProvider); !ok {
		t.Error("provider remora-oauth deleted")
	}
	for _, name := range []string{"remora-oauth-codex", "remora-oauth-grok", "remora-oauth-x"} {
		if len(h.eng.RulesNamed(name)) != 1 {
			t.Errorf("rule %s: %+v", name, h.eng.RulesNamed(name))
		}
	}
	h.sync(t)
	if got := h.eng.Mutations(); len(got) != 0 {
		t.Errorf("second Sync made calls %q", ops(got))
	}
	if len(h.eng.RulesNamed("remora-oauth-x")) != 1 {
		t.Error("internal rule lost on second Sync")
	}
}

func TestSync_EngineWiped(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	ctx := context.Background()
	before, _ := h.st.ClientKeyByValue(ctx, c1Value)

	h.eng.Reset()
	h.sync(t)
	after, err := h.st.ClientKeyByValue(ctx, c1Value)
	if err != nil {
		t.Fatal(err)
	}
	vk, ok := h.eng.VK(VirtualKeyName(after.ID))
	if !ok {
		t.Fatal("virtual key not recreated")
	}
	if after.VKID != vk.ID || after.VKValue != vk.Value || after.VKValue == before.VKValue {
		t.Errorf("stored VK %q %q, engine %q %q, before %q", after.VKID, after.VKValue, vk.ID, vk.Value, before.VKValue)
	}
	rules := h.eng.RulesNamed("remora:alias:fast")
	if len(rules) != 1 {
		t.Fatalf("rules = %+v", rules)
	}
	ids, _ := h.st.AliasRuleIDs(ctx)
	if ids["fast"] != rules[0].ID {
		t.Errorf("rule id %q, engine %q", ids["fast"], rules[0].ID)
	}
	for _, name := range []string{"up-a", "up-b"} {
		if _, ok := h.eng.Provider(name); !ok {
			t.Errorf("provider %s not recreated", name)
		}
	}
	if _, ok := h.eng.Key("up-b", "up-b-key"); !ok {
		t.Error("key not recreated")
	}
}

func TestSync_AliasChange(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	h.eng.Mutations()
	h.write(t, putAll(nil, chat("fast", "up-b/m1", "up-a/m1")))
	h.sync(t)

	got := h.eng.Mutations()
	if len(got) != 1 || got[0].Op != "UpdateRoutingRule" {
		t.Fatalf("calls = %q", ops(got))
	}
	r := got[0].Arg.(bifrost.RoutingRule)
	if r.Target != (bifrost.Route{Provider: "up-b", Model: "m1"}) ||
		!reflect.DeepEqual(r.Fallbacks, []bifrost.Route{{Provider: "up-a", Model: "m1"}}) {
		t.Errorf("rule = %+v", r)
	}
}

// TestChange_AliasRecreatedKeepsRuleID recreates an alias inside one Change, which clears its stored rule id in the
// transaction. The pass must compare against the transaction's view, or the commit loses the id the engine holds.
func TestChange_AliasRecreatedKeepsRuleID(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	ctx := context.Background()
	before, err := h.st.AliasRuleIDs(ctx)
	if err != nil || before["fast"] == "" {
		t.Fatalf("AliasRuleIDs = (%v, %v)", before, err)
	}
	if err := h.rec.Change(ctx, func(ctx context.Context, tx *store.Tx) error {
		if err := tx.DeleteAlias(ctx, "fast"); err != nil {
			return err
		}
		return tx.PutAlias(ctx, chat("fast", "up-a/m1", "up-b/m1"))
	}); err != nil {
		t.Fatalf("Change: %v", err)
	}
	after, err := h.st.AliasRuleIDs(ctx)
	if err != nil || after["fast"] != before["fast"] {
		t.Errorf("AliasRuleIDs after recreate = (%v, %v), want fast: %q", after, err, before["fast"])
	}
}

func TestSync_NestedAliasFlattened(t *testing.T) {
	h := newHarness(t)
	h.write(t, putAll([]store.Provider{custom("up-a"), custom("up-c")},
		chat("inner", "up-a/m1"), chat("memory/fast", "inner", "up-c/m1")))
	h.sync(t)
	rules := h.eng.RulesNamed(RuleName("memory/fast"))
	if len(rules) != 1 {
		t.Fatalf("rules = %+v", rules)
	}
	r := rules[0]
	if r.CEL != RuleCEL("memory/fast") || r.Target != (bifrost.Route{Provider: "up-a", Model: "m1"}) ||
		!reflect.DeepEqual(r.Fallbacks, []bifrost.Route{{Provider: "up-c", Model: "m1"}}) {
		t.Errorf("rule = %+v", r)
	}
}

func spreading(name string, st alias.Strategy, refs ...string) alias.Alias {
	a := chat(name, refs...)
	a.Strategy = st
	return a
}

var upABC = []store.Provider{custom("up-a"), custom("up-b"), custom("up-c")}

func route(ref string) bifrost.Route {
	p, m, _ := strings.Cut(ref, "/")
	return bifrost.Route{Provider: p, Model: m}
}

func routes(refs ...string) []bifrost.Route {
	out := make([]bifrost.Route, 0, len(refs))
	for _, r := range refs {
		out = append(out, route(r))
	}
	return out
}

// memberRules returns the n member rules of alias name, failing unless exactly n exist with one rule each.
func (h *harness) memberRules(t *testing.T, name string, n int) []bifrost.RoutingRule {
	t.Helper()
	var out []bifrost.RoutingRule
	for i := 1; i <= n; i++ {
		rs := h.eng.RulesNamed(MemberRuleName(name, i))
		if len(rs) != 1 {
			t.Fatalf("rules %s = %+v", MemberRuleName(name, i), rs)
		}
		out = append(out, rs[0])
	}
	if rs := h.eng.RulesNamed(MemberRuleName(name, n+1)); len(rs) != 0 {
		t.Fatalf("extra member rule %s = %+v", MemberRuleName(name, n+1), rs)
	}
	return out
}

func TestSync_SpreadingAliasRulePerMember(t *testing.T) {
	h := newHarness(t)
	refs := []string{"up-a/m1", "up-b/m1", "up-c/m1"}
	h.write(t, putAll(upABC, spreading("spread", alias.StrategyRandom, refs...)))
	h.sync(t)
	def := h.eng.RulesNamed(RuleName("spread"))
	if len(def) != 1 || def[0].CEL != DefaultRuleCEL("spread", refs) || def[0].Target != route(refs[0]) ||
		!reflect.DeepEqual(def[0].Fallbacks, routes(refs[1], refs[2])) {
		t.Fatalf("default rule = %+v", def)
	}
	ms := h.memberRules(t, "spread", 3)
	prios := map[int]bool{def[0].Priority: true}
	for i, r := range ms {
		want := append(slices.Clone(refs[i+1:]), refs[:i]...)
		if r.CEL != MemberRuleCEL("spread", refs[i]) || r.Target != route(refs[i]) || !reflect.DeepEqual(r.Fallbacks, routes(want...)) {
			t.Errorf("member rule %d = %+v, want target %s fallbacks %v", i+1, r, refs[i], want)
		}
		prios[r.Priority] = true
	}
	if len(prios) != 4 {
		t.Errorf("priorities not distinct: %v", prios)
	}
	ids, _ := h.st.AliasRuleIDs(context.Background())
	if ids["spread"] != def[0].ID {
		t.Errorf("stored rule id %q, want the default rule's %q", ids["spread"], def[0].ID)
	}
	h.eng.Mutations()
	h.sync(t)
	if got := h.eng.Mutations(); len(got) != 0 {
		t.Errorf("second Sync made calls %q", ops(got))
	}
}

func TestSync_SpreadingAliasDeduplicatesChain(t *testing.T) {
	h := newHarness(t)
	var got map[string]alias.Chain
	h.rec.Publish = func(c map[string]alias.Chain) { got = c }
	h.write(t, putAll(upABC, chat("inner", "up-a/m1", "up-b/m1"), spreading("outer", alias.StrategyP2C, "inner", "up-a/m1")))
	h.sync(t)
	h.memberRules(t, "outer", 2)
	if want := (alias.Chain{Strategy: alias.StrategyP2C, Members: []string{"up-a/m1", "up-b/m1"}}); !reflect.DeepEqual(got["outer"], want) {
		t.Errorf("published %+v, want %+v", got["outer"], want)
	}
}

func TestFilterDropsProviderWithoutAccount(t *testing.T) {
	h := newHarness(t)
	h.withOAuth()
	h.write(t, putAll([]store.Provider{custom("up-a")},
		chat("mixed", "antigravity/m", "up-a/m"), chat("subscription-only", "antigravity/m")))
	available := false
	h.rec.Filter = func(chain []alias.Target) ([]alias.Target, []string) {
		if available {
			return chain, nil
		}
		kept := slices.DeleteFunc(chain, func(target alias.Target) bool { return target.Provider == "antigravity" })
		return kept, []string{"antigravity"}
	}
	const message = "alias member skipped: no enabled, signed-in account"
	check := func(wantMixed bifrost.Route, wantLogs int) {
		t.Helper()
		h.sync(t)
		if rules := h.eng.RulesNamed(RuleName("mixed")); len(rules) != 1 || rules[0].Target != wantMixed {
			t.Fatalf("mixed rules = %+v, want target %+v", rules, wantMixed)
		}
		if rules := h.eng.RulesNamed(RuleName("subscription-only")); len(rules) != 1 || rules[0].Target != route(bifrost.OAuthProvider+"/antigravity/m") {
			t.Fatalf("all dropped: alias must keep its original members, got %+v", rules)
		}
		if log := h.log.String(); strings.Count(log, message) != wantLogs || strings.Contains(log, "alias=subscription-only") {
			t.Fatalf("want %d skip logs for mixed only, got %s", wantLogs, log)
		}
	}
	check(route("up-a/m"), 1)
	check(route("up-a/m"), 1)
	available = true
	check(route(bifrost.OAuthProvider+"/antigravity/m"), 1)
	available = false
	check(route("up-a/m"), 2)
}

func TestSync_SpreadingAliasOneLiveMember(t *testing.T) {
	h := newHarness(t)
	var got map[string]alias.Chain
	h.rec.Publish = func(c map[string]alias.Chain) { got = c }
	h.rec.Filter = func(chain []alias.Target) ([]alias.Target, []string) {
		return slices.DeleteFunc(chain, func(t alias.Target) bool { return t.Provider != "up-a" }), nil
	}
	h.write(t, putAll(upABC, spreading("spread", alias.StrategyRoundRobin, "up-a/m1", "up-b/m1", "up-c/m1")))
	h.sync(t)
	if def := h.eng.RulesNamed(RuleName("spread")); len(def) != 1 || def[0].CEL != RuleCEL("spread") || len(def[0].Fallbacks) != 0 {
		t.Errorf("default rule = %+v", def)
	}
	h.memberRules(t, "spread", 0)
	if _, ok := got["spread"]; ok || got == nil {
		t.Errorf("published %+v, want a map without spread", got)
	}
}

func TestSync_SpreadingAliasAllCooling(t *testing.T) {
	h := newHarness(t)
	h.rec.Filter = func([]alias.Target) ([]alias.Target, []string) { return nil, nil }
	h.write(t, putAll(upABC, spreading("spread", alias.StrategyLeastUsed, "up-a/m1", "up-b/m1", "up-c/m1")))
	h.sync(t)
	h.memberRules(t, "spread", 3)
}

func TestSync_CoolingMemberLosesItsRule(t *testing.T) {
	h := newHarness(t)
	var got map[string]alias.Chain
	h.rec.Publish = func(c map[string]alias.Chain) { got = c }
	h.write(t, putAll(upABC, spreading("spread", alias.StrategyRandom, "up-a/m1", "up-b/m1", "up-c/m1")))
	h.sync(t)
	h.rec.Filter = func(chain []alias.Target) ([]alias.Target, []string) {
		return slices.DeleteFunc(chain, func(t alias.Target) bool { return t.Provider == "up-b" }), nil
	}
	h.sync(t)
	ms := h.memberRules(t, "spread", 2)
	if ms[1].Target != route("up-c/m1") || !reflect.DeepEqual(ms[1].Fallbacks, routes("up-a/m1")) {
		t.Errorf("member rule 2 = %+v", ms[1])
	}
	if !reflect.DeepEqual(got["spread"].Members, []string{"up-a/m1", "up-c/m1"}) {
		t.Errorf("published %+v", got["spread"])
	}
}

func TestSync_PriorityAndFillFirstOneRule(t *testing.T) {
	for _, st := range []alias.Strategy{alias.StrategyPriority, alias.StrategyFillFirst} {
		h := newHarness(t)
		var got map[string]alias.Chain
		h.rec.Publish = func(c map[string]alias.Chain) { got = c }
		h.write(t, putAll(upABC, spreading("ordered", st, "up-a/m1", "up-b/m1", "up-c/m1")))
		h.sync(t)
		if def := h.eng.RulesNamed(RuleName("ordered")); len(def) != 1 || def[0].CEL != RuleCEL("ordered") || len(def[0].Fallbacks) != 2 {
			t.Errorf("%s: rule = %+v", st, def)
		}
		h.memberRules(t, "ordered", 0)
		if len(got) != 0 {
			t.Errorf("%s: published %+v", st, got)
		}
	}
}

func TestSync_StrategyChangeRemovesMemberRules(t *testing.T) {
	h := newHarness(t)
	h.write(t, putAll(upABC, spreading("spread", alias.StrategyRandom, "up-a/m1", "up-b/m1", "up-c/m1")))
	h.sync(t)
	h.write(t, putAll(nil, spreading("spread", alias.StrategyPriority, "up-a/m1", "up-b/m1", "up-c/m1")))
	h.sync(t)
	h.memberRules(t, "spread", 0)
	var n int
	if err := h.st.DB().QueryRowContext(context.Background(), "SELECT count(*) FROM engine_sync WHERE object LIKE 'rule:spread#%'").Scan(&n); err != nil || n != 0 {
		t.Errorf("engine_sync member rows = (%d, %v), want 0", n, err)
	}
}

func TestSync_SubscriptionMemberRule(t *testing.T) {
	h := newHarness(t)
	h.withOAuth()
	h.write(t, putAll(upABC, spreading("spread", alias.StrategyRandom, "codex/m", "up-a/m1")))
	h.sync(t)
	ms := h.memberRules(t, "spread", 2)
	if ms[0].CEL != MemberRuleCEL("spread", "codex/m") || ms[0].Target != (bifrost.Route{Provider: bifrost.OAuthProvider, Model: "codex/m"}) {
		t.Errorf("member rule 1 = %+v", ms[0])
	}
	if !reflect.DeepEqual(ms[1].Fallbacks, []bifrost.Route{{Provider: bifrost.OAuthProvider, Model: "codex/m"}}) {
		t.Errorf("member rule 2 = %+v", ms[1])
	}
}

func TestPublishOnlyAfterCommit(t *testing.T) {
	h := newHarness(t)
	var calls []map[string]alias.Chain
	h.rec.Publish = func(c map[string]alias.Chain) { calls = append(calls, c) }
	h.write(t, putAll(upABC, spreading("spread", alias.StrategyRandom, "up-a/m1", "up-b/m1", "up-c/m1")))
	h.sync(t)
	want := map[string]alias.Chain{"spread": {Strategy: alias.StrategyRandom, Members: []string{"up-a/m1", "up-b/m1", "up-c/m1"}}}
	if len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
		t.Fatalf("after Sync: %+v", calls)
	}

	ctx := context.Background()
	if err := h.rec.Change(ctx, func(context.Context, *store.Tx) error { return errors.New("refused") }); err == nil {
		t.Fatal("failed Change succeeded")
	}
	if len(calls) != 1 {
		t.Fatalf("failed Change published: %+v", calls)
	}

	err := h.rec.Batch(ctx, func(ctx context.Context) error {
		if err := h.rec.Change(ctx, putAll(nil, spreading("two", alias.StrategyP2C, "up-a/m2", "up-b/m2"))); err != nil {
			return err
		}
		if len(calls) != 1 {
			t.Errorf("published inside the batch: %+v", calls)
		}
		return h.rec.Change(ctx, putAll(nil, chat("plain", "up-c/m3")))
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || len(calls[1]) != 2 {
		t.Errorf("after Batch: %+v", calls)
	}
}

func TestDefaultRuleCELExcludesOnlyLiveMembers(t *testing.T) {
	refs := []string{"up-a/m1", `up-b/we"ird`}
	want := RuleCEL("x") + ` && !("x-remora-first" in headers && headers["x-remora-first"] in ["up-a/m1", "up-b/we\"ird"])`
	if got := DefaultRuleCEL("x", refs); got != want {
		t.Errorf("DefaultRuleCEL = %s\nwant %s", got, want)
	}
	if got, want := MemberRuleCEL("x", `up-b/we"ird`), RuleCEL("x")+` && "x-remora-first" in headers && headers["x-remora-first"] == "up-b/we\"ird"`; got != want {
		t.Errorf("MemberRuleCEL = %s\nwant %s", got, want)
	}
	if got := MemberRuleName("x", 2); got != RuleName("x")+"#2" {
		t.Errorf("MemberRuleName = %s", got)
	}
}

func TestSync_BadAliasSkipped(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.write(t, putAll(nil, chat("x", "nope")))
	h.sync(t)
	if len(h.eng.RulesNamed(RuleName("fast"))) != 1 {
		t.Error("rule for fast missing")
	}
	if len(h.eng.RulesNamed(RuleName("x"))) != 0 {
		t.Error("rule for x pushed")
	}
	if !strings.Contains(h.log.String(), "level=ERROR") || !strings.Contains(h.log.String(), "alias=x") {
		t.Errorf("log = %q", h.log.String())
	}

	// A rule pushed while the alias was valid is removed once it breaks.
	h.write(t, putAll(nil, chat("x", "up-a/m2")))
	h.sync(t)
	if len(h.eng.RulesNamed(RuleName("x"))) != 1 {
		t.Fatal("rule for x missing once valid")
	}
	h.write(t, putAll(nil, chat("x", "nope")))
	h.sync(t)
	if len(h.eng.RulesNamed(RuleName("x"))) != 0 {
		t.Error("rule for broken alias x kept")
	}
	ids, _ := h.st.AliasRuleIDs(context.Background())
	if _, ok := ids["x"]; ok {
		t.Errorf("rule id of broken alias kept: %v", ids)
	}
}

func TestSync_DisabledKeyDeactivatesVK(t *testing.T) {
	h := newHarness(t)
	c1 := h.base(t)
	h.sync(t)
	h.eng.Mutations()
	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		_, err := tx.PutClientKey(ctx, store.ClientKey{ID: c1, Name: "c1", Allow: []string{"*"}, Enabled: false}, "")
		return err
	})
	h.sync(t)
	got := h.eng.Mutations()
	if len(got) != 1 || got[0].Op != "UpdateVirtualKey" || got[0].Arg.(bifrost.VirtualKey).Active {
		t.Fatalf("calls = %+v", got)
	}
	if vk, _ := h.eng.VK(VirtualKeyName(c1)); vk.Active {
		t.Error("virtual key still active")
	}
}

func TestSync_KeyUpdateSendsSecret(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	h.eng.Mutations()
	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		return tx.PutProviderKey(ctx, store.ProviderKey{ID: "up-a-key", Provider: "up-a", Name: "main", Secret: "test-secret-up-a", Enabled: false})
	})
	h.sync(t)
	got := h.eng.Mutations()
	if len(got) != 1 || got[0].Op != "UpdateKey" {
		t.Fatalf("calls = %q", ops(got))
	}
	if k := got[0].Arg.(bifrost.Key); k.Value != "test-secret-up-a" || k.Enabled {
		t.Errorf("UpdateKey sent %+v", k)
	}
}

func TestSync_RulePrioritiesUniqueAndStable(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	// A rule remora does not own holds the first free priority; it is deleted only after the pushes.
	h.eng.SeedRule(bifrost.RoutingRule{Name: "hand-made", CEL: "true", Target: bifrost.Route{Provider: "up-a"}, Priority: RulePriorityBase})
	h.write(t, putAll(nil, chat("b", "up-a/m1", "up-b/m1"), chat("d", "up-b/m1")))
	h.sync(t)

	prio := func() map[string]int {
		out := map[string]int{}
		for _, name := range []string{"b", "d", "fast", "a", "c"} {
			if rs := h.eng.RulesNamed(RuleName(name)); len(rs) == 1 {
				out[name] = rs[0].Priority
			}
		}
		return out
	}
	first := prio()
	seen := map[int]bool{}
	for name, p := range first {
		if p < RulePriorityBase || seen[p] {
			t.Errorf("alias %s has priority %d (all: %v)", name, p, first)
		}
		seen[p] = true
	}
	if len(first) != 3 {
		t.Fatalf("priorities = %v", first)
	}

	// New aliases sorting before and between existing ones leave the existing priorities alone.
	h.eng.Mutations()
	h.write(t, putAll(nil, chat("a", "up-a/m1"), chat("c", "up-b/m1")))
	h.sync(t)
	second := prio()
	for name, p := range first {
		if second[name] != p {
			t.Errorf("alias %s moved from priority %d to %d", name, p, second[name])
		}
	}
	for _, c := range h.eng.Mutations() {
		if c.Op != "CreateRoutingRule" {
			t.Errorf("unexpected %s %s", c.Op, c.Name)
		}
	}
}

func TestSync_DedupesRuleNames(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	keep := h.eng.RulesNamed(RuleName("fast"))[0]
	h.eng.SeedRule(bifrost.RoutingRule{Name: RuleName("fast"), CEL: RuleCEL("fast"), Target: bifrost.Route{Provider: "up-a", Model: "m1"}, Priority: 5})
	h.sync(t)
	rules := h.eng.RulesNamed(RuleName("fast"))
	if len(rules) != 1 || rules[0].ID != keep.ID {
		t.Errorf("rules = %+v, want only %s", rules, keep.ID)
	}
}

func TestSync_KeyMovedBetweenProviders(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		return tx.PutProviderKey(ctx, store.ProviderKey{ID: "up-a-key", Provider: "up-b", Name: "moved", Secret: "test-secret-moved", Enabled: true})
	})
	h.sync(t)
	if _, ok := h.eng.Key("up-a", "up-a-key"); ok {
		t.Error("key still under up-a")
	}
	if k, ok := h.eng.Key("up-b", "up-a-key"); !ok || k.Value != "test-secret-moved" {
		t.Errorf("key under up-b = %+v, %v", k, ok)
	}
}

func TestChange_RecoveryRepushesTouched(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	h.eng.Mutations()
	h.eng.FailOnce("CreateRoutingRule")

	err := h.rec.Change(context.Background(), func(ctx context.Context, tx *store.Tx) error {
		p := custom("up-a")
		p.BaseURL = "http://up-a.test/v2"
		if err := tx.PutProvider(ctx, p); err != nil {
			return err
		}
		return tx.PutAlias(ctx, chat("slow", "up-a/m2"))
	})
	if err == nil {
		t.Fatal("Change succeeded")
	}
	var updates []bifrost.Provider
	for _, c := range h.eng.Mutations() {
		if c.Op == "UpdateProvider" && c.Name == "up-a" {
			updates = append(updates, c.Arg.(bifrost.Provider))
		}
	}
	if len(updates) != 2 || updates[0].BaseURL != "http://up-a.test/v2" || updates[1].BaseURL != "http://up-a.test" {
		t.Fatalf("up-a updates = %+v, want the change then the committed state", updates)
	}
	if p, _ := h.eng.Provider("up-a"); p.BaseURL != "http://up-a.test" {
		t.Errorf("engine up-a = %+v", p)
	}
	h.sync(t)
	if got := h.eng.Mutations(); len(got) != 0 {
		t.Errorf("Sync after recovery made calls %q", ops(got))
	}
}

func TestChange_RollsBackOnEngineError(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	h.eng.Mutations()
	h.eng.FailOnce("CreateRoutingRule")

	err := h.rec.Change(context.Background(), func(ctx context.Context, tx *store.Tx) error {
		return tx.PutAlias(ctx, chat("slow", "up-a/m2"))
	})
	if err == nil {
		t.Fatal("Change succeeded")
	}
	aliases, _ := h.st.Aliases(context.Background())
	if _, ok := aliases["slow"]; ok {
		t.Error("alias slow committed")
	}
	if len(h.eng.RulesNamed(RuleName("slow"))) != 0 {
		t.Error("rule for slow exists")
	}
	got := h.eng.Mutations()
	if len(got) != 1 || got[0].Op != "CreateRoutingRule" {
		t.Errorf("calls = %q, want only the failed create", ops(got))
	}
}

func TestChange_Commits(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	err := h.rec.Change(context.Background(), putAll(nil, chat("slow", "up-a/m2")))
	if err != nil {
		t.Fatal(err)
	}
	rules := h.eng.RulesNamed(RuleName("slow"))
	if len(rules) != 1 {
		t.Fatalf("rules = %+v", rules)
	}
	ids, _ := h.st.AliasRuleIDs(context.Background())
	if ids["slow"] != rules[0].ID {
		t.Errorf("rule id %q, engine %q", ids["slow"], rules[0].ID)
	}
}

func TestChange_Invalid(t *testing.T) {
	builtin := func(name, typ string) store.Provider {
		return store.Provider{Name: name, Kind: store.KindBuiltin, Type: typ}
	}
	cases := []struct {
		name     string
		reserved []string
		change   func(ctx context.Context, tx *store.Tx) error
		wantErr  error // nil: accepted
	}{
		{"custom named like a standard provider", nil, putAll([]store.Provider{custom("openai")}), ErrInvalid},
		{"builtin with an unknown type", nil, putAll([]store.Provider{builtin("up-z", "up-z")}), ErrInvalid},
		{"builtin named unlike its type", nil, putAll([]store.Provider{builtin("or", "openrouter")}), ErrInvalid},
		{"custom without base URL", nil, putAll([]store.Provider{{Name: "up-n", Kind: store.KindOpenAICompatible}}), ErrInvalid},
		{"soniox without the adapter", nil, putAll([]store.Provider{{Name: "soniox", Kind: store.KindSoniox, BaseURL: "http://x.test"}}), ErrInvalid},
		{"alias named like a provider model", nil, putAll(nil, chat("up-a/x", "up-a/m1")), nil},
		{"alias named like a standard provider model", nil, putAll(nil, chat("openai/x", "up-a/m1")), nil},
		{"cycle", nil, putAll(nil, chat("p", "q"), chat("q", "p")), alias.ErrCycle},
		{"unknown member provider", nil, putAll(nil, chat("y", "nobody/m1")), ErrInvalid},
		{"store provider remora-oauth", nil, putAll([]store.Provider{custom("remora-oauth")}), ErrInvalid},
		{"store provider remora-x", nil, putAll([]store.Provider{custom("remora-x")}), ErrInvalid},
		{"reserved provider name", []string{"codex", "grok"}, putAll([]store.Provider{custom("codex")}), ErrInvalid},
		{"alias named like a subscription model", []string{"codex", "grok"}, putAll(nil, chat("grok/fast", "up-a/m1")), nil},
		{"fallback provider without key", nil, func(ctx context.Context, tx *store.Tx) error {
			if err := tx.PutProvider(ctx, custom("up-k")); err != nil {
				return err
			}
			return tx.PutAlias(ctx, chat("y", "up-a/m1", "up-k/m1"))
		}, ErrInvalid},
		{"engine reference as key value", nil, func(ctx context.Context, tx *store.Tx) error {
			return tx.PutProviderKey(ctx, store.ProviderKey{ID: "up-a-key", Provider: "up-a", Name: "main", Secret: "env.SECRET", Enabled: true})
		}, ErrInvalid},
		{"reserved provider as member", []string{"codex", "grok"}, putAll(nil, chat("y", "codex/gpt-x")), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.base(t)
			h.rec.Reserved = tc.reserved
			h.sync(t)
			h.eng.Mutations()
			lists := h.eng.Lists()

			err := h.rec.Change(context.Background(), tc.change)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Change: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) || !errors.Is(err, ErrInvalid) {
				t.Fatalf("Change = %v, want %v and ErrInvalid", err, tc.wantErr)
			}
			if got := h.eng.Mutations(); len(got) != 0 || h.eng.Lists() != lists {
				t.Errorf("engine calls %q, lists %d → %d", ops(got), lists, h.eng.Lists())
			}
			aliases, _ := h.st.Aliases(context.Background())
			if len(aliases) != 1 {
				t.Errorf("store changed: aliases %v", aliases)
			}
		})
	}
}

func TestSync_InvalidProviderFails(t *testing.T) {
	h := newHarness(t)
	h.write(t, putAll([]store.Provider{custom("openai")}))
	if err := h.rec.Sync(context.Background()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Sync = %v, want ErrInvalid", err)
	}
	if got := h.eng.Mutations(); len(got) != 0 {
		t.Errorf("calls %q", ops(got))
	}
}

func TestRun(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.rec.Interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.rec.Run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(h.eng.RulesNamed(RuleName("fast"))) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	h.eng.Reset() // the timer pass recreates it
	for len(h.eng.RulesNamed(RuleName("fast"))) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if len(h.eng.RulesNamed(RuleName("fast"))) != 1 {
		t.Error("Run did not reconcile")
	}
}

func TestNames(t *testing.T) {
	if got, want := RuleCEL(`memory/fast`), `model == "remora-alias/memory/fast" && provider in ["", "openai", "typesafe"]`; got != want {
		t.Errorf("RuleCEL = %q, want %q", got, want)
	}
	if got := RuleName("memory/fast"); got != "remora:alias:memory/fast" {
		t.Errorf("RuleName = %q", got)
	}
	if got := VirtualKeyName("id-1"); got != "remora:key:id-1" {
		t.Errorf("VirtualKeyName = %q", got)
	}
}

func TestSynced(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	if h.rec.Synced() {
		t.Fatal("Synced before any Sync")
	}
	h.eng.FailOnce("CreateRoutingRule")
	if err := h.rec.Sync(context.Background()); err == nil {
		t.Fatal("Sync with a failing engine: want an error")
	}
	if h.rec.Synced() {
		t.Fatal("Synced after a failed Sync")
	}
	h.sync(t)
	if !h.rec.Synced() {
		t.Fatal("not Synced after a successful Sync")
	}
}

func TestChange_RecoveryAfterFailedDeletes(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.write(t, putAll([]store.Provider{custom("up-c")}))
	h.sync(t)
	h.eng.Mutations()
	h.eng.FailOnce("DeleteProvider")

	// Only deletions: the rule and up-c's key go, then deleting up-c fails and the store rolls back.
	err := h.rec.Change(context.Background(), func(ctx context.Context, tx *store.Tx) error {
		if err := tx.DeleteAlias(ctx, "fast"); err != nil {
			return err
		}
		return tx.DeleteProvider(ctx, "up-c")
	})
	if err == nil {
		t.Fatal("Change succeeded")
	}
	if len(h.eng.RulesNamed(RuleName("fast"))) != 1 {
		t.Error("rule for fast not restored after the failed change")
	}
	if _, ok := h.eng.Key("up-c", "up-c-key"); !ok {
		t.Error("key of up-c not restored after the failed change")
	}
	h.eng.Mutations()
	h.sync(t)
	if got := h.eng.Mutations(); len(got) != 0 {
		t.Errorf("Sync after recovery made calls %q", ops(got))
	}
}

func TestSync_PrimaryTargetWithoutKeySkipped(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	// up-c has no key: it cannot be a rule target, first member or not.
	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		if err := tx.PutProvider(ctx, custom("up-c")); err != nil {
			return err
		}
		return tx.PutAlias(ctx, chat("keyless", "up-c/m1", "up-a/m1"))
	})
	h.sync(t)
	if len(h.eng.RulesNamed(RuleName("keyless"))) != 0 {
		t.Error("rule pushed with a keyless provider as its target")
	}
	if len(h.eng.RulesNamed(RuleName("fast"))) != 1 {
		t.Error("rule for fast missing: the bad alias blocked the pass")
	}
	if !strings.Contains(h.log.String(), "alias=keyless") || !strings.Contains(h.log.String(), "has no key") {
		t.Errorf("log = %q", h.log.String())
	}
}

func TestSynced_ClearedByAFailedPassThatChangedTheEngine(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	h.sync(t)
	// A pass that fails after calling the engine leaves it partly reconciled.
	h.write(t, putAll(nil, chat("slow", "up-a/m2")))
	h.eng.FailOnce("CreateRoutingRule")
	if err := h.rec.Sync(context.Background()); err == nil {
		t.Fatal("Sync with a failing engine: want an error")
	}
	if h.rec.Synced() {
		t.Fatal("still Synced after a pass that changed the engine and failed")
	}
	h.sync(t)
	if !h.rec.Synced() {
		t.Fatal("not Synced after a successful Sync")
	}
}

// TestSynced_WaitsForEveryAlsoStep: /v1 opens only once a SyncAll has run every Also step without an error, so a
// subscription account the store disables is never served by an OAuth engine that has not heard of it yet.
func TestSynced_WaitsForEveryAlsoStep(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	fail := true
	h.rec.Also = []func(context.Context) error{func(context.Context) error {
		if fail {
			return errors.New("oauth engine unreachable")
		}
		return nil
	}}
	if err := h.rec.SyncAll(context.Background()); err == nil {
		t.Fatal("SyncAll with a failing Also step: want an error")
	}
	if h.rec.Synced() {
		t.Fatal("Synced although the Also step failed")
	}
	fail = false
	if err := h.rec.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !h.rec.Synced() {
		t.Fatal("not Synced after a full SyncAll")
	}
	// Once open, a later Also failure alone does not close /v1: the front door still holds the store's state.
	fail = true
	_ = h.rec.SyncAll(context.Background())
	if !h.rec.Synced() {
		t.Fatal("a later Also failure closed /v1")
	}
}

// The front door appends /v1/<endpoint> to a provider's base URL, while providers publish their base URL with the
// /v1 the OpenAI SDKs expect. Either form must reach the same endpoint.
func TestEngineProviderBaseURLDropsV1(t *testing.T) {
	r := &Reconciler{}
	cases := []struct {
		kind store.ProviderKind
		typ  string
		name string
		in   string
		want string
	}{
		{store.KindOpenAICompatible, "", "oc", "https://llm.example.com/v1", "https://llm.example.com"},
		{store.KindOpenAICompatible, "", "oc", "https://llm.example.com/v1/", "https://llm.example.com"},
		{store.KindOpenAICompatible, "", "oc", "https://llm.example.com/api/v1", "https://llm.example.com/api"},
		{store.KindOpenAICompatible, "", "oc", "https://llm.example.com/api", "https://llm.example.com/api"},
		{store.KindOpenAICompatible, "", "oc", "https://llm.example.com/", "https://llm.example.com"},
		{store.KindOpenAICompatible, "", "oc", "https://llm.example.com/v1beta", "https://llm.example.com/v1beta"},
		{store.KindTypeSafeCompatible, "", "ts", "https://ts.example.com/v1", "https://ts.example.com"},
		{store.KindOpenAICompatible, "", "oc", "http://v1", "http://v1"},
		{store.KindOpenAICompatible, "", "oc", "http://v1/", "http://v1"},
		{store.KindOpenAICompatible, "", "oc", "http://v1:8080/v1", "http://v1:8080"},
		{store.KindBuiltin, "openrouter", "openrouter", "https://router.example.com/api/v1", "https://router.example.com/api"},
		{store.KindBuiltin, "openrouter", "openrouter", "", ""},
	}
	for _, c := range cases {
		p := store.Provider{Name: c.name, Kind: c.kind, Type: c.typ, BaseURL: c.in}
		got, err := r.engineProvider(p, nil, nil)
		if err != nil {
			t.Fatalf("engineProvider(%+v): %v", p, err)
		}
		if got.BaseURL != c.want {
			t.Errorf("%s base URL %q: engine gets %q, want %q", c.kind, c.in, got.BaseURL, c.want)
		}
	}
}

func TestSurplusEngineProvider(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	const testRoot = "http://127.0.0.1:8123/s/a"

	cases := []struct {
		name      string
		baseURL   string
		provider  store.Provider
		want      bifrost.Provider
		wantErrIs error
	}{
		{
			name:     "default no floor no zdr",
			provider: store.Provider{Name: "sp", Kind: store.KindSurplus},
			want: bifrost.Provider{
				Name:     "sp",
				BaseType: "openai",
				BaseURL:  surplus.DefaultBaseURL,
				RequestPathOverrides: map[string]string{
					"embedding":   surplus.DefaultBaseURL + "/v1/embeddings",
					"list_models": surplus.DefaultBaseURL + "/v1/models",
				},
			},
		},
		{
			name:     "min_discount zero treated as none",
			provider: store.Provider{Name: "sp", Kind: store.KindSurplus, MinDiscount: intPtr(0)},
			want: bifrost.Provider{
				Name:     "sp",
				BaseType: "openai",
				BaseURL:  surplus.DefaultBaseURL,
				RequestPathOverrides: map[string]string{
					"embedding":   surplus.DefaultBaseURL + "/v1/embeddings",
					"list_models": surplus.DefaultBaseURL + "/v1/models",
				},
			},
		},
		{
			name:     "min_discount 30",
			provider: store.Provider{Name: "sp", Kind: store.KindSurplus, MinDiscount: intPtr(30)},
			want: bifrost.Provider{
				Name:     "sp",
				BaseType: "openai",
				BaseURL:  surplus.DefaultBaseURL + "/min30",
				RequestPathOverrides: map[string]string{
					"embedding":   surplus.DefaultBaseURL + "/v1/embeddings",
					"list_models": surplus.DefaultBaseURL + "/v1/models",
				},
			},
		},
		{
			name:     "zdr only",
			provider: store.Provider{Name: "sp", Kind: store.KindSurplus, ZDR: true},
			want: bifrost.Provider{
				Name:     "sp",
				BaseType: "openai",
				BaseURL:  surplus.DefaultBaseURL + "/zdr",
				RequestPathOverrides: map[string]string{
					"embedding":   surplus.DefaultBaseURL + "/zdr/v1/embeddings",
					"list_models": surplus.DefaultBaseURL + "/zdr/v1/models",
				},
			},
		},
		{
			name:     "zdr and min_discount 30",
			provider: store.Provider{Name: "sp", Kind: store.KindSurplus, MinDiscount: intPtr(30), ZDR: true},
			want: bifrost.Provider{
				Name:     "sp",
				BaseType: "openai",
				BaseURL:  surplus.DefaultBaseURL + "/zdr/min30",
				RequestPathOverrides: map[string]string{
					"embedding":   surplus.DefaultBaseURL + "/zdr/v1/embeddings",
					"list_models": surplus.DefaultBaseURL + "/zdr/v1/models",
				},
			},
		},
		{
			name:     "test override enables private network and trims slash",
			baseURL:  testRoot + "/",
			provider: store.Provider{Name: "sp", Kind: store.KindSurplus, MinDiscount: intPtr(25), ZDR: true},
			want: bifrost.Provider{
				Name:                "sp",
				BaseType:            "openai",
				BaseURL:             testRoot + "/zdr/min25",
				AllowPrivateNetwork: true,
				RequestPathOverrides: map[string]string{
					"embedding":   testRoot + "/zdr/v1/embeddings",
					"list_models": testRoot + "/zdr/v1/models",
				},
			},
		},
		{
			name:     "default base url with trailing slash keeps private network false",
			baseURL:  surplus.DefaultBaseURL + "/",
			provider: store.Provider{Name: "sp", Kind: store.KindSurplus, AllowPrivateNetwork: true},
			want: bifrost.Provider{
				Name:                "sp",
				BaseType:            "openai",
				BaseURL:             surplus.DefaultBaseURL,
				AllowPrivateNetwork: false,
				RequestPathOverrides: map[string]string{
					"embedding":   surplus.DefaultBaseURL + "/v1/embeddings",
					"list_models": surplus.DefaultBaseURL + "/v1/models",
				},
			},
		},
		{
			name:      "builtin name rejected",
			provider:  store.Provider{Name: "openai", Kind: store.KindSurplus},
			wantErrIs: ErrInvalid,
		},
		{
			name:      "base_url rejected",
			provider:  store.Provider{Name: "sp", Kind: store.KindSurplus, BaseURL: "https://example.com/v1"},
			wantErrIs: ErrInvalid,
		},
		{
			name:      "type rejected",
			provider:  store.Provider{Name: "sp", Kind: store.KindSurplus, Type: "openai"},
			wantErrIs: ErrInvalid,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &Reconciler{SurplusBaseURL: tc.baseURL}
			got, err := r.engineProvider(tc.provider, nil, nil)
			if tc.wantErrIs != nil {
				if !errors.Is(err, tc.wantErrIs) {
					t.Fatalf("engineProvider = (%+v, %v), want %v", got, err, tc.wantErrIs)
				}
				return
			}
			if err != nil {
				t.Fatalf("engineProvider: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestSync_KindChangeInPlace(t *testing.T) {
	h := newHarness(t)
	h.write(t, putAll(
		[]store.Provider{{Name: "sp", Kind: store.KindOpenAICompatible, BaseURL: surplus.DefaultBaseURL + "/v1"}},
		chat("fast", "sp/m1"),
	))
	h.sync(t)

	rulesBefore := h.eng.RulesNamed(RuleName("fast"))
	if len(rulesBefore) != 1 {
		t.Fatalf("rules before = %+v", rulesBefore)
	}
	h.eng.Mutations()

	min30 := 30
	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		return tx.PutProvider(ctx, store.Provider{Name: "sp", Kind: store.KindSurplus, MinDiscount: &min30})
	})
	h.sync(t)

	gotOps := ops(h.eng.Mutations())
	wantOps := []string{"UpdateProvider sp"}
	if !slices.Equal(gotOps, wantOps) {
		t.Fatalf("mutations = %q, want %q (must update in place without deleting provider, keys or rules)", gotOps, wantOps)
	}

	p, ok := h.eng.Provider("sp")
	if !ok {
		t.Fatal("provider sp missing after kind change")
	}
	wantProvider := bifrost.Provider{
		Name:     "sp",
		BaseType: "openai",
		BaseURL:  surplus.DefaultBaseURL + "/min30",
		RequestPathOverrides: map[string]string{
			"embedding":   surplus.DefaultBaseURL + "/v1/embeddings",
			"list_models": surplus.DefaultBaseURL + "/v1/models",
		},
	}
	if !reflect.DeepEqual(p, wantProvider) {
		t.Errorf("engine provider = %+v, want %+v", p, wantProvider)
	}
	if k, ok := h.eng.Key("sp", "sp-key"); !ok || k.Value != "test-secret-sp" {
		t.Errorf("key after kind change = %+v, %v", k, ok)
	}
	rulesAfter := h.eng.RulesNamed(RuleName("fast"))
	if !reflect.DeepEqual(rulesAfter, rulesBefore) {
		t.Errorf("rules after = %+v, want unchanged %+v", rulesAfter, rulesBefore)
	}
}

func TestSync_CostAliasRulesFollowRank(t *testing.T) {
	h := newHarness(t)
	var got map[string]alias.Chain
	h.rec.Publish = func(c map[string]alias.Chain) { got = c }
	h.rec.Rank = func(_ alias.Alias, refs []string) ([]string, []int64) {
		if !slices.Equal(refs, []string{"up-a/m1", "up-b/m1", "up-c/m1"}) {
			t.Errorf("Rank refs = %v", refs)
		}
		return []string{"up-c/m1", "up-a/m1", "up-b/m1"}, []int64{1, 2, -1}
	}
	h.write(t, putAll(upABC, spreading("cheap", alias.StrategyCost, "up-a/m1", "up-b/m1", "up-c/m1")))
	h.sync(t)

	ordered := []string{"up-c/m1", "up-a/m1", "up-b/m1"}
	def := h.eng.RulesNamed(RuleName("cheap"))
	if len(def) != 1 || def[0].CEL != DefaultRuleCEL("cheap", ordered) ||
		def[0].Target != route("up-c/m1") || !reflect.DeepEqual(def[0].Fallbacks, routes("up-a/m1", "up-b/m1")) {
		t.Fatalf("default rule = %+v", def)
	}
	ms := h.memberRules(t, "cheap", 3)
	// Member rule 1 (up-c/m1): fallbacks in cost order [up-a/m1, up-b/m1].
	if ms[0].CEL != MemberRuleCEL("cheap", "up-c/m1") || ms[0].Target != route("up-c/m1") ||
		!reflect.DeepEqual(ms[0].Fallbacks, routes("up-a/m1", "up-b/m1")) {
		t.Errorf("member rule 1 = %+v", ms[0])
	}
	// Member rule 2 (up-a/m1): fallbacks in cost order [up-c/m1, up-b/m1] (NOT rotation [up-b/m1, up-c/m1]).
	if ms[1].CEL != MemberRuleCEL("cheap", "up-a/m1") || ms[1].Target != route("up-a/m1") ||
		!reflect.DeepEqual(ms[1].Fallbacks, routes("up-c/m1", "up-b/m1")) {
		t.Errorf("member rule 2 = %+v", ms[1])
	}
	// Member rule 3 (up-b/m1): fallbacks in cost order [up-c/m1, up-a/m1].
	if ms[2].CEL != MemberRuleCEL("cheap", "up-b/m1") || ms[2].Target != route("up-b/m1") ||
		!reflect.DeepEqual(ms[2].Fallbacks, routes("up-c/m1", "up-a/m1")) {
		t.Errorf("member rule 3 = %+v", ms[2])
	}
	wantChain := alias.Chain{Strategy: alias.StrategyCost, Members: ordered, Prices: []int64{1, 2, -1}}
	if !reflect.DeepEqual(got["cheap"], wantChain) {
		t.Errorf("published = %+v, want %+v", got["cheap"], wantChain)
	}
}

func TestSync_CostAliasNilRankIsDeclared(t *testing.T) {
	h := newHarness(t)
	var got map[string]alias.Chain
	h.rec.Publish = func(c map[string]alias.Chain) { got = c }
	h.write(t, putAll(upABC, spreading("cheap", alias.StrategyCost, "up-a/m1", "up-b/m1", "up-c/m1")))
	h.sync(t)

	refs := []string{"up-a/m1", "up-b/m1", "up-c/m1"}
	def := h.eng.RulesNamed(RuleName("cheap"))
	if len(def) != 1 || def[0].CEL != DefaultRuleCEL("cheap", refs) ||
		def[0].Target != route("up-a/m1") || !reflect.DeepEqual(def[0].Fallbacks, routes("up-b/m1", "up-c/m1")) {
		t.Fatalf("default rule = %+v", def)
	}
	ms := h.memberRules(t, "cheap", 3)
	if ms[1].Target != route("up-b/m1") || !reflect.DeepEqual(ms[1].Fallbacks, routes("up-a/m1", "up-c/m1")) {
		t.Errorf("member rule 2 = %+v, want fallbacks [up-a/m1, up-c/m1]", ms[1])
	}
	wantChain := alias.Chain{Strategy: alias.StrategyCost, Members: refs, Prices: []int64{-1, -1, -1}}
	if !reflect.DeepEqual(got["cheap"], wantChain) {
		t.Errorf("published = %+v, want %+v", got["cheap"], wantChain)
	}
}

func TestSync_CostAliasReorderUpdatesOnlyChangedRules(t *testing.T) {
	h := newHarness(t)
	order := []string{"up-a/m1", "up-b/m1", "up-c/m1"}
	prices := []int64{10, 20, 30}
	h.rec.Rank = func(_ alias.Alias, _ []string) ([]string, []int64) {
		return slices.Clone(order), slices.Clone(prices)
	}
	h.write(t, putAll(upABC,
		spreading("cheap", alias.StrategyCost, "up-a/m1", "up-b/m1", "up-c/m1"),
		chat("steady", "up-a/m2"),
	))
	h.sync(t)

	// Same order -> no UpdateRoutingRule.
	h.eng.Mutations()
	h.sync(t)
	if got := ops(h.eng.Mutations()); len(got) != 0 {
		t.Fatalf("same order made mutations %q, want none", got)
	}

	// Reorder cost alias -> cost rules updated, steady alias untouched.
	order = []string{"up-b/m1", "up-a/m1", "up-c/m1"}
	prices = []int64{5, 20, 30}
	h.sync(t)
	gotOps := ops(h.eng.Mutations())
	if len(gotOps) == 0 {
		t.Fatal("reorder produced no mutations, want rule updates")
	}
	for _, op := range gotOps {
		if strings.Contains(op, RuleName("steady")) {
			t.Errorf("unchanged alias steady was mutated: %q", op)
		}
		if !strings.HasPrefix(op, "UpdateRoutingRule ") {
			t.Errorf("unexpected mutation %q on reorder", op)
		}
	}

	// Same new order again -> no UpdateRoutingRule.
	h.sync(t)
	if got := ops(h.eng.Mutations()); len(got) != 0 {
		t.Fatalf("second Sync at new order made mutations %q, want none", got)
	}
}

func TestSync_CostAliasOneLiveMember(t *testing.T) {
	h := newHarness(t)
	var got map[string]alias.Chain
	h.rec.Publish = func(c map[string]alias.Chain) { got = c }
	h.rec.Filter = func(chain []alias.Target) ([]alias.Target, []string) {
		return slices.DeleteFunc(chain, func(t alias.Target) bool { return t.Provider != "up-b" }), nil
	}
	h.write(t, putAll(upABC, spreading("cheap", alias.StrategyCost, "up-a/m1", "up-b/m1", "up-c/m1")))
	h.sync(t)

	def := h.eng.RulesNamed(RuleName("cheap"))
	if len(def) != 1 || def[0].CEL != RuleCEL("cheap") || def[0].Target != route("up-b/m1") || len(def[0].Fallbacks) != 0 {
		t.Errorf("default rule = %+v", def)
	}
	h.memberRules(t, "cheap", 0)
	want := alias.Chain{Strategy: alias.StrategyCost, Members: []string{"up-b/m1"}, Prices: []int64{-1}}
	if !reflect.DeepEqual(got["cheap"], want) {
		t.Errorf("published = %+v, want %+v", got["cheap"], want)
	}
}

func TestPublishRuleAliasesIncludesMemberRules(t *testing.T) {
	h := newHarness(t)
	var calls []map[string]string
	h.rec.RuleAliases = func(ids map[string]string) { calls = append(calls, ids) }
	h.write(t, putAll(upABC,
		spreading("cheap", alias.StrategyCost, "up-a/m1", "up-b/m1", "up-c/m1"),
		chat("plain", "up-a/m2"),
	))
	h.sync(t)

	if len(calls) != 1 {
		t.Fatalf("RuleAliases calls = %d, want 1", len(calls))
	}
	got := calls[0]
	var cheapCount, plainCount int
	for _, name := range got {
		switch name {
		case "cheap":
			cheapCount++
		case "plain":
			plainCount++
		default:
			t.Errorf("unexpected alias name %q in ruleAliases", name)
		}
	}
	if cheapCount != 4 {
		t.Errorf("cheap rule count = %d (%v), want 4 (default + 3 member rules)", cheapCount, got)
	}
	if plainCount != 1 {
		t.Errorf("plain rule count = %d (%v), want 1", plainCount, got)
	}
	// Verify every actual engine rule id of cheap and plain is present.
	defCheap := h.eng.RulesNamed(RuleName("cheap"))[0]
	if got[defCheap.ID] != "cheap" {
		t.Errorf("default cheap id %q -> %q", defCheap.ID, got[defCheap.ID])
	}
	for _, mr := range h.memberRules(t, "cheap", 3) {
		if got[mr.ID] != "cheap" {
			t.Errorf("member rule %s id %q -> %q", mr.Name, mr.ID, got[mr.ID])
		}
	}
	defPlain := h.eng.RulesNamed(RuleName("plain"))[0]
	if got[defPlain.ID] != "plain" {
		t.Errorf("plain id %q -> %q", defPlain.ID, got[defPlain.ID])
	}

	// Failed Change must not call RuleAliases.
	if err := h.rec.Change(context.Background(), func(context.Context, *store.Tx) error {
		return errors.New("refused")
	}); err == nil {
		t.Fatal("failed Change succeeded")
	}
	if len(calls) != 1 {
		t.Fatalf("failed Change called RuleAliases: %d calls", len(calls))
	}
}

func TestSync_CostAliasSingletonPublishesChainForStickiness(t *testing.T) {
	h := newHarness(t)
	var got map[string]alias.Chain
	h.rec.Publish = func(c map[string]alias.Chain) { got = c }
	h.rec.Rank = func(_ alias.Alias, _ []string) ([]string, []int64) {
		return []string{"up-b/m1"}, []int64{420_000}
	}
	h.write(t, putAll(upABC, spreading("cheap", alias.StrategyCost, "up-a/m1", "up-b/m1")))
	h.sync(t)

	// Only default rule exists (no member rules), yet singleton chain is still published for session stickiness.
	if ms := h.eng.RulesNamed(MemberRuleName("cheap", 1)); len(ms) != 0 {
		t.Fatalf("unexpected member rules for singleton cost alias: %+v", ms)
	}
	want := alias.Chain{Strategy: alias.StrategyCost, Members: []string{"up-b/m1"}, Prices: []int64{420_000}}
	if !reflect.DeepEqual(got["cheap"], want) {
		t.Errorf("published = %+v, want %+v", got["cheap"], want)
	}
}

func TestSync_DisabledOrCoolingKeySentDisabled(t *testing.T) {
	h := newHarness(t)
	live := map[string]bool{"k-live": true, "k-cool": false, "k-dis": true}
	h.rec.KeyLive = func(id string) bool { return live[id] }

	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		if err := tx.PutProvider(ctx, custom("up-a")); err != nil {
			return err
		}
		for _, k := range []store.ProviderKey{
			{ID: "k-live", Provider: "up-a", Name: "live", Secret: "sk-live", Enabled: true},
			{ID: "k-cool", Provider: "up-a", Name: "cool", Secret: "sk-cool", Enabled: true},
			{ID: "k-dis", Provider: "up-a", Name: "dis", Secret: "sk-dis", Enabled: true, DisabledReason: "401 credential rejected"},
		} {
			if err := tx.PutProviderKey(ctx, k); err != nil {
				return err
			}
		}
		return nil
	})
	h.sync(t)

	for id, wantEnabled := range map[string]bool{"k-live": true, "k-cool": false, "k-dis": false} {
		k, ok := h.eng.Key("up-a", id)
		if !ok {
			t.Fatalf("missing engine key %s", id)
		}
		if k.Enabled != wantEnabled {
			t.Errorf("key %s Enabled = %v, want %v", id, k.Enabled, wantEnabled)
		}
	}

	// Flipping KeyLive pushes exactly one UpdateKey.
	h.eng.Mutations()
	live["k-cool"] = true
	h.sync(t)
	got := h.eng.Mutations()
	if len(got) != 1 || got[0].Op != "UpdateKey" {
		t.Fatalf("mutations after KeyLive flip = %q, want [UpdateKey]", ops(got))
	}
	k := got[0].Arg.(bifrost.Key)
	if k.ID != "k-cool" || !k.Enabled {
		t.Errorf("UpdateKey = %+v, want k-cool Enabled=true", k)
	}
}

func TestSync_StrategyChangeUpdatesProvider(t *testing.T) {
	h := newHarness(t)
	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		if err := tx.PutProvider(ctx, custom("up-a")); err != nil {
			return err
		}
		return tx.PutProviderKey(ctx, store.ProviderKey{
			ID: "up-a-key", Provider: "up-a", Name: "main", Secret: "sk-main", Enabled: true,
		})
	})
	h.sync(t)
	if p, ok := h.eng.Provider("up-a"); !ok || p.KeySelection != "" {
		t.Fatalf("initial provider = (%+v, %v), want KeySelection \"\"", p, ok)
	}

	h.eng.Mutations()
	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		p := custom("up-a")
		p.KeyStrategy = alias.StrategyP2C
		return tx.PutProvider(ctx, p)
	})
	h.sync(t)

	got := h.eng.Mutations()
	if len(got) != 1 || got[0].Op != "UpdateProvider" {
		t.Fatalf("mutations after strategy change = %q, want [UpdateProvider]", ops(got))
	}
	if p := got[0].Arg.(bifrost.Provider); p.KeySelection != "p2c" {
		t.Errorf("UpdateProvider KeySelection = %q, want p2c", p.KeySelection)
	}

	// Changing to priority with key priority 5 updates provider key_selection and key weight.
	h.eng.Mutations()
	p5 := 5
	h.write(t, func(ctx context.Context, tx *store.Tx) error {
		p := custom("up-a")
		p.KeyStrategy = alias.StrategyPriority
		if err := tx.PutProvider(ctx, p); err != nil {
			return err
		}
		return tx.PutProviderKey(ctx, store.ProviderKey{
			ID: "up-a-key", Provider: "up-a", Name: "main", Secret: "sk-main", Enabled: true, Priority: &p5,
		})
	})
	h.sync(t)

	got = h.eng.Mutations()
	if !slices.Equal(ops(got), []string{"UpdateProvider up-a", "UpdateKey up-a-key"}) {
		t.Fatalf("mutations after priority change = %q, want [UpdateProvider up-a, UpdateKey up-a-key]", ops(got))
	}
	if p := got[0].Arg.(bifrost.Provider); p.KeySelection != "priority" {
		t.Errorf("UpdateProvider KeySelection = %q, want priority", p.KeySelection)
	}
	if k := got[1].Arg.(bifrost.Key); k.Weight != 6 {
		t.Errorf("UpdateKey Weight = %v, want 6", k.Weight)
	}
}

type debugLogRecord struct {
	level slog.Level
	msg   string
	attrs map[string]slog.Value
}

type debugLogCapture struct {
	mu      sync.Mutex
	records []debugLogRecord
}

func (c *debugLogCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *debugLogCapture) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]slog.Value, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value
		return true
	})
	c.mu.Lock()
	c.records = append(c.records, debugLogRecord{level: r.Level, msg: r.Message, attrs: attrs})
	c.mu.Unlock()
	return nil
}

func (c *debugLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *debugLogCapture) WithGroup(string) slog.Handler      { return c }

func (c *debugLogCapture) passLogs() []debugLogRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []debugLogRecord
	for _, r := range c.records {
		if r.msg == "reconcile pass" {
			out = append(out, r)
		}
	}
	return out
}

func (c *debugLogCapture) clear() {
	c.mu.Lock()
	c.records = nil
	c.mu.Unlock()
}

func TestSyncLogsWaitAndPass(t *testing.T) {
	h := newHarness(t)
	h.base(t)
	capture := &debugLogCapture{}
	h.rec.Log = slog.New(capture)

	// First Sync forces a full pass.
	h.sync(t)
	first := capture.passLogs()
	if len(first) != 1 {
		t.Fatalf("first Sync pass log count = %d, want 1", len(first))
	}
	if first[0].level != slog.LevelDebug {
		t.Errorf("level = %v, want DEBUG", first[0].level)
	}
	if v, ok := first[0].attrs["forced"]; !ok || !v.Bool() {
		t.Errorf("first Sync forced = (%v, %v), want true", v, ok)
	}

	// Second Sync blocks on syncMu held by another goroutine for >=50ms.
	capture.clear()
	locked := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.rec.syncMu.Lock()
		defer h.rec.syncMu.Unlock()
		close(locked)
		time.Sleep(60 * time.Millisecond)
	}()
	<-locked
	h.sync(t)
	<-done

	logs := capture.passLogs()
	if len(logs) != 1 {
		t.Fatalf("second Sync pass log count = %d, want 1", len(logs))
	}
	rec := logs[0]
	if rec.level != slog.LevelDebug {
		t.Errorf("level = %v, want DEBUG", rec.level)
	}
	waitVal, ok := rec.attrs["wait_ms"]
	if !ok {
		t.Fatalf("missing wait_ms attr in %+v", rec.attrs)
	}
	if waitVal.Int64() < 50 {
		t.Errorf("wait_ms = %d, want >= 50", waitVal.Int64())
	}
	for _, k := range []string{"push_ms", "commit_ms"} {
		val, ok := rec.attrs[k]
		if !ok {
			t.Errorf("missing %s attr in %+v", k, rec.attrs)
		} else if val.Int64() < 0 {
			t.Errorf("%s = %d, want >= 0", k, val.Int64())
		}
	}
	if v, ok := rec.attrs["forced"]; !ok || v.Bool() {
		t.Errorf("second Sync forced = (%v, %v), want false", v, ok)
	}
}

func TestReconcileCrashRecoveryReplaysPendingUndo(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "remora.db")
	sealer, err := store.NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	st.SetSealer(sealer)
	eng := reconciletest.New()
	rec := &Reconciler{Store: st, Engine: eng}

	if err := st.Write(ctx, func(tx *store.Tx) error {
		if err := tx.PutProvider(ctx, store.Provider{
			Name: "up-a", Kind: store.KindOpenAICompatible, BaseURL: "https://a.example/v1",
		}); err != nil {
			return err
		}
		if err := tx.PutProviderKey(ctx, store.ProviderKey{
			ID: "k-a", Provider: "up-a", Name: "main", Secret: "sk-a", Enabled: true,
		}); err != nil {
			return err
		}
		return tx.PutAlias(ctx, alias.Alias{
			Name: "fast", Kind: alias.KindChat, Members: []alias.Member{{Ref: "up-a/m1"}},
		})
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := rec.Sync(ctx); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	// Simulate a crash between WriteWithUndo commit and PendingWrite.Commit: mutate store + engine, then close store.
	actx, _ := st.WithPendingAudit(ctx, store.AuditEntry{
		At: time.Now(), Principal: "session", OperationID: "deleteAlias", Diff: map[string]any{"name": "fast"},
	})
	if _, err := st.WriteWithUndo(actx, func(tx *store.Tx) error {
		if err := tx.DeleteAlias(actx, "fast"); err != nil {
			return err
		}
		if err := tx.PutProvider(actx, store.Provider{
			Name: "up-b", Kind: store.KindOpenAICompatible, BaseURL: "https://b.example/v1",
		}); err != nil {
			return err
		}
		return tx.PutProviderKey(actx, store.ProviderKey{
			ID: "k-b", Provider: "up-b", Name: "main", Secret: "sk-b", Enabled: true,
		})
	}); err != nil {
		t.Fatalf("WriteWithUndo: %v", err)
	}
	// Pretend the engine already received a partial push before the process died.
	if err := eng.CreateProvider(ctx, bifrost.Provider{Name: "up-b", BaseType: "openai", BaseURL: "https://b.example/v1"}); err != nil {
		t.Fatalf("engine CreateProvider: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Restart: Open replays pending_undo, then initial Sync reconciles the engine back to the restored store.
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen Open: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	st2.SetSealer(sealer)
	if err := st2.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	rec2 := &Reconciler{Store: st2, Engine: eng}
	if err := rec2.Sync(ctx); err != nil {
		t.Fatalf("recovery Sync: %v", err)
	}

	if _, ok, err := st2.Alias(ctx, "fast"); !ok || err != nil {
		t.Errorf("restored alias fast = (%v, %v), want (true, nil)", ok, err)
	}
	if entries, total, err := st2.ListAudit(ctx, "", 10, 0); err != nil || total != 0 || len(entries) != 0 {
		t.Errorf("audit after recovery = (%d, %+v, %v), want 0", total, entries, err)
	}
	if got := eng.RulesNamed(RuleName("fast")); len(got) != 1 {
		t.Errorf("engine rules for fast after recovery = %+v, want 1", got)
	}
	ps, err := eng.ListProviders(ctx)
	if err != nil {
		t.Fatalf("ListProviders: %v", err)
	}
	if len(ps) != 1 || ps[0].Name != "up-a" {
		t.Errorf("engine providers after recovery = %+v, want only up-a", ps)
	}
}

func TestSync_AttemptTimeoutAndSlowMember(t *testing.T) {
	all := []string{"up-a/m1", "up-b/m1", "up-c/m1"}
	for _, tc := range []struct {
		name  string
		st    alias.Strategy
		slow  []string
		cel   string
		rules int // member rules
	}{
		{"priority", alias.StrategyPriority, nil, RuleCEL("quick"), 0},
		{"priority, one slow", alias.StrategyPriority, all[:1], DefaultRuleCEL("quick", all[:1]), 1},
		{"cost, one slow", alias.StrategyCost, all[:1], DefaultRuleCEL("quick", []string{"up-b/m1", "up-c/m1", "up-a/m1"}), 3},
		{"cost, one live", alias.StrategyCost, all[:2], DefaultRuleCEL("quick", all[:2]), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.rec.SplitSlow = func(chain []alias.Target, limit int) (live, slow []alias.Target) {
				if limit != 30 {
					t.Errorf("limit = %d, want 30", limit)
				}
				for _, c := range chain {
					if slices.Contains(tc.slow, c.Provider+"/"+c.Model) {
						slow = append(slow, c)
					} else {
						live = append(live, c)
					}
				}
				return live, slow
			}
			var got map[string]alias.Chain
			h.rec.Publish = func(c map[string]alias.Chain) { got = c }
			quick, plain := spreading("quick", tc.st, all...), spreading("plain", tc.st, all...)
			quick.AttemptTimeoutSeconds = 30
			h.write(t, putAll(upABC, quick, plain))
			h.sync(t)

			live := slices.DeleteFunc(slices.Clone(all), func(r string) bool { return slices.Contains(tc.slow, r) })
			def := h.eng.RulesNamed(RuleName("quick"))
			if len(def) != 1 || def[0].CEL != tc.cel || def[0].Target != route(live[0]) ||
				len(def[0].Fallbacks) != len(live)-1 || def[0].AttemptTimeoutMS != 30_000 {
				t.Fatalf("default rule = %+v", def)
			}
			ms := h.memberRules(t, "quick", tc.rules)
			for i, ref := range tc.slow {
				r := ms[len(ms)-len(tc.slow)+i]
				if r.CEL != MemberRuleCEL("quick", ref) || r.Target != route(ref) ||
					!reflect.DeepEqual(r.Fallbacks, routes(live...)) || r.AttemptTimeoutMS != 30_000 {
					t.Errorf("rule of slow %s = %+v", ref, r)
				}
			}
			for _, ref := range tc.slow {
				if slices.Contains(got["quick"].Members, ref) {
					t.Errorf("published chain %v holds the slow %s", got["quick"].Members, ref)
				}
			}
			// An alias without an attempt timeout keeps its whole chain and no deadline.
			if p := h.eng.RulesNamed(RuleName("plain")); len(p) != 1 || p[0].Target != route(all[0]) ||
				len(p[0].Fallbacks) != 2 || p[0].AttemptTimeoutMS != 0 {
				t.Errorf("plain rule = %+v", p)
			}
		})
	}
}
