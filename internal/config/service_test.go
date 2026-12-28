package config

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/store"
)

// exportDoc exports w and parses the marshalled document, as `remora export` followed by `remora apply` does.
func exportDoc(t *testing.T, w *world) (File, []byte) {
	t.Helper()
	f, err := w.service().Export(context.Background())
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	b, err := Marshal(f)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	doc, err := Parse(b)
	if err != nil {
		t.Fatalf("Parse(Marshal(Export())): %v\n%s", err, b)
	}
	return doc, b
}

func mustParse(t *testing.T, src string) File {
	t.Helper()
	f, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse: %v\n%s", err, src)
	}
	return f
}

func TestExportValidatesAgainstSchema(t *testing.T) {
	w := populated()
	doc, b := exportDoc(t, w)
	for _, v := range []string{"sk-or-stored-secret", "sk-up-stored-secret", "sk-up-stored-backup", "sk-client-stored"} {
		if strings.Contains(string(b), v) {
			t.Errorf("export shows the secret %q:\n%s", v, b)
		}
	}
	if err := checkSchema(b); err != nil {
		t.Errorf("schema: %v", err)
	}
	if got := doc.Providers[1].Keys; !reflect.DeepEqual(got, []FileSecretKey{
		{Name: "backup", Value: "env:REMORA_PROVIDER_UP_A_BACKUP"}, {Name: "main", Value: "env:REMORA_PROVIDER_UP_A_MAIN"},
	}) {
		t.Errorf("up-a keys = %+v", got)
	}
	for _, k := range doc.Keys {
		if k.Value != "" {
			t.Errorf("client key %s exported with value %q", k.Name, k.Value)
		}
	}
	for _, a := range doc.Aliases {
		if want := map[string]string{"inner": "round-robin"}[a.Name]; a.Strategy != want {
			t.Errorf("alias %s exported with strategy %q, want %q", a.Name, a.Strategy, want)
		}
	}
	if doc.Keys[2].Name != "off" || doc.Keys[2].Enabled == nil || *doc.Keys[2].Enabled {
		t.Errorf("disabled key exported as %+v", doc.Keys[2])
	}
}

func TestMarshalSortsByName(t *testing.T) {
	f := File{
		Providers: []FileProvider{
			{Name: "b", Kind: "soniox", Keys: []FileSecretKey{{Name: "z", Value: "env:Z"}, {Name: "a", Value: "env:A"}}},
			{Name: "a", Kind: "soniox"},
		},
		Aliases: []FileAlias{{Name: "y", Kind: "chat", Members: []string{"b/2", "a/1"}}, {Name: "x", Kind: "chat", Members: []string{"a/1"}}},
		Keys:    []FileKey{{Name: "k2"}, {Name: "k1"}},
	}
	b, err := Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(b)
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if got.Version != 1 || got.Providers[0].Name != "a" || got.Providers[1].Keys[0].Name != "a" ||
		got.Aliases[0].Name != "x" || got.Keys[0].Name != "k1" {
		t.Errorf("not sorted:\n%s", b)
	}
	if !reflect.DeepEqual(got.Aliases[1].Members, []string{"b/2", "a/1"}) {
		t.Errorf("members reordered: %v", got.Aliases[1].Members)
	}
	if f.Providers[0].Name != "b" {
		t.Error("Marshal sorted its argument in place")
	}
}

func TestRoundTripNoDiff(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	changes, err := w.service().Plan(context.Background(), doc, nil, true)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if changes == nil || len(changes) != 0 {
		t.Errorf("changes = %#v, want []Change{}", changes)
	}
}

func TestRoundTripWithSecretsNoDiff(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	sec := Secrets{
		EnvName("openrouter", "main"): "sk-or-stored-secret",
		EnvName("up-a", "main"):       "sk-up-stored-secret",
		EnvName("up-a", "backup"):     "sk-up-stored-backup",
	}
	changes, err := w.service().Plan(context.Background(), doc, sec, true)
	if err != nil || len(changes) != 0 {
		t.Errorf("Plan = %+v, %v; want no changes", changes, err)
	}
	// Applying a document with no changes changes nothing.
	applied, err := w.service().Apply(context.Background(), doc, sec, true)
	if err != nil || len(applied) != 0 || len(w.calls()) != 0 {
		t.Errorf("Apply = %+v, %v; calls %v", applied, err, w.calls())
	}
}

func TestPlanSecretUnsetKeeps(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	changes, err := w.service().Plan(context.Background(), doc, Secrets{"UNRELATED": "x"}, true)
	if err != nil || len(changes) != 0 {
		t.Errorf("Plan = %+v, %v; want no changes", changes, err)
	}
}

func TestPlanSecretChanged(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	doc.Keys[0].Value = "env:FULL_KEY"
	sec := Secrets{EnvName("up-a", "main"): "sk-rotated", "FULL_KEY": "sk-client-new"}
	ctx := context.Background()
	changes, err := w.service().Plan(ctx, doc, sec, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []Change{
		{Op: "update", Kind: "provider", Name: "up-a", Fields: []string{"keys"}},
		{Op: "update", Kind: "key", Name: "full", Fields: []string{"value"}},
	}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %+v, want %+v", changes, want)
	}
	if _, err := w.service().Apply(ctx, doc, sec, true); err != nil {
		t.Fatal(err)
	}
	p := w.providers["up-a"]
	if !reflect.DeepEqual(p.Keys, []ProviderKey{{Name: "backup", Value: "sk-up-stored-backup"}, {Name: "main", Value: "sk-rotated"}}) {
		t.Errorf("up-a keys after apply = %+v", p.Keys)
	}
	k, _ := w.keyByName("full")
	if w.values[k.ID] != "sk-client-new" {
		t.Errorf("full value = %q", w.values[k.ID])
	}
	if again, _ := w.service().Plan(ctx, doc, sec, true); len(again) != 0 {
		t.Errorf("second plan = %+v", again)
	}
}

func TestPlanSecretUnsetNewProvider(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	doc.Providers = append(doc.Providers, FileProvider{
		Name: "new", Kind: "openai-compatible", BaseURL: "http://upstream.test/new",
		Keys: []FileSecretKey{{Name: "main", Value: "env:" + EnvName("new", "main")}},
	})
	_, err := w.service().Plan(context.Background(), doc, nil, true)
	if err == nil || !strings.Contains(err.Error(), "env:REMORA_PROVIDER_NEW_MAIN") || !strings.Contains(err.Error(), `"new"`) {
		t.Fatalf("err = %v, want one naming env:REMORA_PROVIDER_NEW_MAIN and the provider", err)
	}
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("err %v is not ErrInvalid", err)
	}

	// A new key on an existing provider, and a new client key, need their secrets too.
	doc, _ = exportDoc(t, w)
	doc.Providers[0].Keys = append(doc.Providers[0].Keys, FileSecretKey{Name: "extra", Value: "env:OR_EXTRA"})
	if _, err := w.service().Plan(context.Background(), doc, nil, true); err == nil || !strings.Contains(err.Error(), "env:OR_EXTRA") {
		t.Errorf("new provider key: err = %v", err)
	}
	doc, _ = exportDoc(t, w)
	doc.Keys = append(doc.Keys, FileKey{Name: "svc", Value: "env:SVC_KEY", Allow: []string{"*"}})
	if _, err := w.service().Plan(context.Background(), doc, nil, true); err == nil || !strings.Contains(err.Error(), "env:SVC_KEY") {
		t.Errorf("new client key: err = %v", err)
	}
}

func TestPlanDiff(t *testing.T) {
	tests := []struct {
		name  string
		edit  func(f *File)
		prune bool
		want  []Change
	}{
		{"added alias", func(f *File) {
			f.Aliases = append(f.Aliases, FileAlias{Name: "x", Kind: "chat", Members: []string{"fast"}})
		}, true, []Change{{Op: "create", Kind: "alias", Name: "x", Fields: []string{}}}},
		{"reordered members", func(f *File) {
			for i := range f.Aliases {
				if f.Aliases[i].Name == "fast" {
					f.Aliases[i].Members = []string{"openrouter/vendor/model-a", "inner"}
				}
			}
		}, true, []Change{{Op: "update", Kind: "alias", Name: "fast", Fields: []string{"members"}}}},
		{"several alias fields", func(f *File) {
			f.Aliases[1].Capabilities, f.Aliases[1].ContextWindow = nil, 0 // fast
		}, true, []Change{{Op: "update", Kind: "alias", Name: "fast", Fields: []string{"capabilities", "context_window"}}}},
		{"alias strategy", func(f *File) {
			f.Aliases[1].Strategy = "round-robin" // fast
		}, true, []Change{{Op: "update", Kind: "alias", Name: "fast", Fields: []string{"strategy"}}}},
		{
			"removed key with prune", func(f *File) { f.Keys = f.Keys[:2] }, true,
			[]Change{{Op: "delete", Kind: "key", Name: "off", Fields: []string{}}},
		},
		{"removed key without prune", func(f *File) { f.Keys = f.Keys[:2] }, false, []Change{}},
		{"key allow and enabled", func(f *File) {
			f.Keys[1].Allow = []string{"fast"}
			f.Keys[2].Enabled = nil
		}, true, []Change{
			{Op: "update", Kind: "key", Name: "limited", Fields: []string{"allow"}},
			{Op: "update", Kind: "key", Name: "off", Fields: []string{"enabled"}},
		}},
		{"provider fields", func(f *File) {
			f.Providers[1].BaseURL = "http://upstream.test/other"
			f.Providers[1].AllowPrivateNetwork = false
		}, true, []Change{{Op: "update", Kind: "provider", Name: "up-a", Fields: []string{"base_url", "allow_private_network"}}}},
		{
			"removed provider key with prune", func(f *File) { f.Providers[1].Keys = f.Providers[1].Keys[1:] }, true,
			[]Change{{Op: "update", Kind: "provider", Name: "up-a", Fields: []string{"keys"}}},
		},
		{"removed provider key without prune", func(f *File) { f.Providers[1].Keys = f.Providers[1].Keys[1:] }, false, []Change{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := populated()
			doc, _ := exportDoc(t, w)
			tt.edit(&doc)
			got, err := w.service().Plan(context.Background(), doc, nil, tt.prune)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("changes = %+v\nwant %+v", got, tt.want)
			}
			if calls := w.calls(); len(calls) != 0 {
				t.Errorf("Plan wrote: %v", calls)
			}
		})
	}
}

const applyOrderDoc = `
providers:
  - {name: p, kind: openai-compatible, base_url: http://upstream.test/p, keys: [{name: main, value: env:P_KEY}]}
aliases:
  - {name: b, kind: chat, members: [a]}
  - {name: a, kind: chat, members: [p/m]}
keys:
  - {name: k, value: env:K_KEY, allow: [b]}
`

func TestApplyOrder(t *testing.T) {
	w := newWorld()
	ctx := context.Background()
	sec := Secrets{"P_KEY": "sk-p", "K_KEY": "sk-k"}
	applied, err := w.service().Apply(ctx, mustParse(t, applyOrderDoc), sec, true)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	want := []string{"create provider p", "create alias a", "create alias b", "create key k"}
	if got := w.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %v, want %v", got, want)
	}
	if len(applied) != 4 || applied[3].Value != "" {
		t.Errorf("applied = %+v", applied)
	}

	// Pruning everything deletes in reverse: keys, then aliases (dependents first), then providers.
	w.log = nil
	if _, err := w.service().Apply(ctx, File{}, nil, true); err != nil {
		t.Fatalf("Apply(empty): %v", err)
	}
	want = []string{"delete key k", "delete alias b", "delete alias a", "delete provider p"}
	if got := w.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("prune calls = %v, want %v", got, want)
	}
}

func TestApplyFailureChangesNothing(t *testing.T) {
	w := newWorld()
	doc := mustParse(t, strings.Replace(applyOrderDoc, "members: [a]", "members: [nowhere]", 1))
	applied, err := w.service().Apply(context.Background(), doc, Secrets{"P_KEY": "sk-p", "K_KEY": "sk-k"}, true)
	var ae *ApplyError
	if !errors.As(err, &ae) || !errors.Is(err, alias.ErrUnknownMember) || ae.Change.Name != "b" {
		t.Fatalf("err = %v, want an *ApplyError for alias b", err)
	}
	if len(applied) != 0 {
		t.Errorf("applied = %+v, want none", applied)
	}
	if got := w.calls(); !reflect.DeepEqual(got, []string{"create provider p", "create alias a"}) {
		t.Errorf("calls = %v", got)
	}
	if len(w.providers) != 0 || len(w.aliases) != 0 {
		t.Errorf("providers %v, aliases %v; want the writes before the failure rolled back", w.providers, w.aliases)
	}
}

func TestApplyNewKeys(t *testing.T) {
	w := newWorld()
	doc := mustParse(t, `
keys:
  - {name: gen, allow: ["*"]}
  - {name: off, value: env:OFF_KEY, allow: ["*"], enabled: false}
`)
	applied, err := w.service().Apply(context.Background(), doc, Secrets{"OFF_KEY": "sk-off"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 2 || applied[0].Name != "gen" || !strings.HasPrefix(applied[0].Value, "sk-generated-") || applied[1].Value != "" {
		t.Errorf("applied = %+v; want gen's generated value only", applied)
	}
	if k, _ := w.keyByName("off"); k.Enabled || w.values[k.ID] != "sk-off" {
		t.Errorf("off = %+v value %q", k, w.values[k.ID])
	}
	// The disabled key is created disabled in one write, never created enabled and then updated.
	if got := w.calls(); !reflect.DeepEqual(got, []string{"create key gen", "create key off"}) {
		t.Errorf("calls = %v", got)
	}
	// A plan never generates.
	if cs, _ := w.service().Plan(context.Background(), mustParse(t, "keys:\n  - {name: other, allow: []}\n"), nil, false); len(cs) != 1 || cs[0].Value != "" {
		t.Errorf("plan = %+v", cs)
	}
}

func TestApplyProviderKeysWithoutPrune(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	doc.Providers[1].Keys = []FileSecretKey{{Name: "main", Value: "env:UP_MAIN"}}
	if _, err := w.service().Apply(context.Background(), doc, Secrets{"UP_MAIN": "sk-new-main"}, false); err != nil {
		t.Fatal(err)
	}
	got := w.providers["up-a"].Keys
	want := []ProviderKey{{Name: "main", Value: "sk-new-main"}, {Name: "backup", Value: "sk-up-stored-backup"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("up-a keys = %+v, want %+v (an unlisted key kept without prune)", got, want)
	}
}

func TestApplyNothingSkipsTheBatch(t *testing.T) {
	w := newWorld()
	// As the reconciler's batch: the engine pass runs only after fn succeeded.
	s := NewService(fakeProviders{w}, fakeAliases{w}, fakeKeys{w}, fakeAccountStrategies{w}, fakeBilling{w}, func(ctx context.Context, fn func(context.Context) error) error {
		if err := fn(ctx); err != nil {
			return err
		}
		return errors.New("engine unavailable")
	})
	if applied, err := s.Apply(context.Background(), File{}, nil, true); err != nil || len(applied) != 0 {
		t.Fatalf("applied %v, err %v; want a no-op apply to succeed without the engine", applied, err)
	}
}

func TestPlanOmittedStrategyMatchesPriority(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	for _, a := range doc.Aliases {
		if a.Name == "fast" && a.Strategy != "" {
			t.Fatalf("fast exported with strategy %q, want omitted", a.Strategy)
		}
	}
	plan, err := w.service().Plan(context.Background(), doc, nil, true)
	if err != nil || len(plan) != 0 {
		t.Errorf("omitted vs stored priority: plan = %+v, %v", plan, err)
	}
	w.aliases["inner"] = alias.Alias{Name: "inner", Kind: alias.KindChat, Members: members("up-a/m1"), Strategy: alias.StrategyRandom}
	plan, err = w.service().Plan(context.Background(), doc, nil, true)
	if err != nil || !reflect.DeepEqual(plan, []Change{{Op: "update", Kind: "alias", Name: "inner", Fields: []string{"strategy"}}}) {
		t.Errorf("random vs round-robin: plan = %+v, %v", plan, err)
	}
}

func TestExportOmitsPriority(t *testing.T) {
	w := populated()
	w.aliases["emb"] = alias.Alias{Name: "emb", Kind: alias.KindEmbeddings, Members: members("up-a/emb-1"), Strategy: alias.StrategyP2C}
	doc, _ := exportDoc(t, w)
	got := map[string]string{}
	for _, a := range doc.Aliases {
		got[a.Name] = a.Strategy
	}
	if want := map[string]string{"emb": "p2c", "fast": "", "inner": "round-robin"}; !reflect.DeepEqual(got, want) {
		t.Errorf("exported strategies = %v, want %v", got, want)
	}
}

func TestPlanAccountStrategies(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	doc.AccountStrategies = map[string]string{"codex": "p2c"}
	changes, err := w.service().Plan(context.Background(), doc, nil, true)
	if want := []Change{{Op: "update", Kind: "account_strategy", Name: "codex", Fields: []string{"strategy"}}}; err != nil || !reflect.DeepEqual(changes, want) {
		t.Errorf("differing: %+v, %v", changes, err)
	}
	w.strats["codex"] = alias.StrategyP2C
	if changes, err := w.service().Plan(context.Background(), doc, nil, true); err != nil || len(changes) != 0 {
		t.Errorf("equal: %+v, %v", changes, err)
	}
	w.strats["grok"] = alias.StrategyP2C
	doc.AccountStrategies = nil
	changes, err = w.service().Plan(context.Background(), doc, nil, true)
	want := []Change{
		{Op: "update", Kind: "account_strategy", Name: "codex", Fields: []string{"strategy"}},
		{Op: "update", Kind: "account_strategy", Name: "grok", Fields: []string{"strategy"}},
	}
	if err != nil || !reflect.DeepEqual(changes, want) {
		t.Errorf("prune resets: %+v, %v", changes, err)
	}
	if changes, err := w.service().Plan(context.Background(), doc, nil, false); err != nil || len(changes) != 0 {
		t.Errorf("without prune an omitted provider is kept: %+v, %v", changes, err)
	}
}

func TestApplyAccountStrategyAtomic(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	doc.Aliases[1].ContextWindow = 1000 // fast
	doc.AccountStrategies = map[string]string{"codex": "least-used"}
	doc.Keys = doc.Keys[:2] // prune deletes "off" after the strategy is written
	w.failOn = "delete key off"
	if _, err := w.service().Apply(context.Background(), doc, nil, true); err == nil {
		t.Fatal("Apply succeeded")
	}
	if w.aliases["fast"].ContextWindow != 131072 || len(w.strats) != 0 || w.nudged != 0 {
		t.Errorf("after a failed apply: fast %+v, strategies %v, nudged %d", w.aliases["fast"], w.strats, w.nudged)
	}
	w.failOn = ""
	if _, err := w.service().Apply(context.Background(), doc, nil, true); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if w.strats["codex"] != alias.StrategyLeastUsed || w.nudged != 1 {
		t.Errorf("after apply: strategies %v, nudged %d", w.strats, w.nudged)
	}
}

func TestExportAccountStrategies(t *testing.T) {
	w := populated()
	if doc, _ := exportDoc(t, w); doc.AccountStrategies != nil {
		t.Errorf("none set: %v", doc.AccountStrategies)
	}
	w.strats = map[string]alias.Strategy{"codex": alias.StrategyP2C, "grok": alias.StrategyRoundRobin}
	doc, b := exportDoc(t, w)
	if !reflect.DeepEqual(doc.AccountStrategies, map[string]string{"codex": "p2c"}) {
		t.Errorf("exported %v", doc.AccountStrategies)
	}
	if err := checkSchema(b); err != nil {
		t.Errorf("schema: %v", err)
	}
}

var hexHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func TestPlanHashStable(t *testing.T) {
	w := populated()
	cur, _ := exportDoc(t, w)
	want := mustParse(t, "aliases:\n  - {name: fast, kind: chat, members: [up-a/m1]}\n")
	h := PlanHash(false, want, Secrets{"A": "1", "B": "2"}, cur)
	if !hexHash.MatchString(h) {
		t.Fatalf("hash %q is not 64 hex chars", h)
	}
	reordered := cur
	reordered.Providers = []FileProvider{cur.Providers[1], cur.Providers[0]}
	reordered.AccountStrategies = map[string]string{}
	cur.AccountStrategies = nil
	if h2 := PlanHash(false, want, Secrets{"B": "2", "A": "1"}, reordered); h2 != PlanHash(false, want, Secrets{"A": "1", "B": "2"}, cur) {
		t.Errorf("order changes the hash")
	}
	if PlanHash(true, want, nil, cur) == PlanHash(false, want, nil, cur) {
		t.Errorf("prune does not change the hash")
	}
}

func TestPlanHashChangesWithDesiredValue(t *testing.T) {
	cur, _ := exportDoc(t, populated())
	b := mustParse(t, "aliases:\n  - {name: fast, kind: chat, members: [up-a/b]}\n")
	c := mustParse(t, "aliases:\n  - {name: fast, kind: chat, members: [up-a/c]}\n")
	if PlanHash(false, b, nil, cur) == PlanHash(false, c, nil, cur) {
		t.Error("a different document gives the same hash")
	}
}

func TestPlanHashChangesWithStore(t *testing.T) {
	w := populated()
	want := mustParse(t, "aliases:\n  - {name: fast, kind: chat, members: [up-a/b]}\n")
	before, _ := exportDoc(t, w)
	a := w.aliases["fast"]
	a.ContextWindow = 1
	w.aliases["fast"] = a
	after, _ := exportDoc(t, w)
	if PlanHash(false, want, nil, before) == PlanHash(false, want, nil, after) {
		t.Error("a store change gives the same hash")
	}
}

func TestPlanHashOmitsSecretValues(t *testing.T) {
	cur, _ := exportDoc(t, populated())
	canon := string(planCanon(false, File{}, Secrets{"UP_MAIN": "sk-very-secret-value"}, cur))
	if strings.Contains(canon, "sk-very-secret-value") {
		t.Fatalf("canonical JSON holds the secret: %s", canon)
	}
	if !strings.Contains(canon, "UP_MAIN") {
		t.Errorf("canonical JSON lacks the secret's name: %s", canon)
	}
	if PlanHash(false, File{}, Secrets{"UP_MAIN": "a"}, cur) == PlanHash(false, File{}, Secrets{"UP_MAIN": "b"}, cur) {
		t.Error("a different secret gives the same hash")
	}
}

// planned plans doc against w and returns its changes and hash, as the API's plan does.
func planned(t *testing.T, w *world, doc File, prune bool) ([]Change, string) {
	t.Helper()
	cs, err := w.service().Plan(context.Background(), doc, nil, prune)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := w.service().Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return cs, PlanHash(prune, doc, nil, cur)
}

func TestApplyPlannedMismatchWritesNothing(t *testing.T) {
	w := populated()
	doc := mustParse(t, "aliases:\n  - {name: fast, kind: chat, members: [up-a/b]}\n")
	_, h := planned(t, w, doc, false)
	a := w.aliases["fast"]
	a.ContextWindow = 1
	w.aliases["fast"] = a
	fresh, freshHash := planned(t, w, doc, false)

	applied, err := w.service().ApplyPlanned(context.Background(), doc, nil, false, h)
	var pm *PlanMismatchError
	if !errors.As(err, &pm) {
		t.Fatalf("err = %v, want *PlanMismatchError", err)
	}
	if len(applied) != 0 || len(w.calls()) != 0 {
		t.Errorf("applied %v, calls %v; want nothing written", applied, w.calls())
	}
	if !reflect.DeepEqual(pm.Changes, fresh) || pm.Hash != freshHash || pm.Hash == h {
		t.Errorf("mismatch = %+v, want changes %+v hash %s", pm, fresh, freshHash)
	}
}

func TestApplyPlannedMatchApplies(t *testing.T) {
	doc := mustParse(t, "aliases:\n  - {name: fast, kind: chat, members: [up-a/b]}\n")
	w := populated()
	want, h := planned(t, w, doc, false)
	got, err := w.service().ApplyPlanned(context.Background(), doc, nil, false, h)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ApplyPlanned = %+v, %v; want %+v", got, err, want)
	}
	w2 := populated()
	if got, err := w2.service().ApplyPlanned(context.Background(), doc, nil, false, ""); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("without a hash = %+v, %v", got, err)
	}
}

func TestPlanPartialAliasAgainstStoredProviders(t *testing.T) {
	w := newWorld()
	for _, p := range []string{"up-a", "up-b"} {
		w.providers[p] = Provider{Name: p, Kind: "openai-compatible", BaseURL: "http://upstream.test/" + p, Keys: []ProviderKey{{Name: "main", Value: "sk-" + p}}}
	}
	w.aliases["fast"] = alias.Alias{Name: "fast", Kind: alias.KindChat, Members: members("up-a/m1"), Strategy: alias.StrategyPriority}
	w.keys["id-1"], w.values["id-1"] = Key{ID: "id-1", Name: "k1", Allow: []string{"*"}, Enabled: true}, "sk-k1"
	doc := mustParse(t, "aliases:\n  - {name: fast, kind: chat, members: [up-b/m1, up-a/m1]}\n")

	cs, err := w.service().Plan(context.Background(), doc, nil, false)
	if want := []Change{{Op: "update", Kind: "alias", Name: "fast", Fields: []string{"members"}}}; err != nil || !reflect.DeepEqual(cs, want) {
		t.Fatalf("plan = %+v, %v; want %+v", cs, err, want)
	}
	if _, err := w.service().Apply(context.Background(), doc, nil, false); err != nil {
		t.Fatal(err)
	}
	if len(w.providers) != 2 || len(w.keys) != 1 || !reflect.DeepEqual(w.aliases["fast"].Members, members("up-b/m1", "up-a/m1")) {
		t.Errorf("after apply: providers %v keys %v fast %+v", w.providers, w.keys, w.aliases["fast"])
	}
}

func TestValidateBilling(t *testing.T) {
	// Twice: named in both providers[].billing and billing.
	twice := `
providers:
  - {name: up-a, kind: openai-compatible, base_url: http://up.test/v1, billing: free}
billing:
  - {provider: up-a, mode: metered}
`
	if _, err := Parse([]byte(twice)); err == nil || !strings.Contains(err.Error(), `billing for "up-a" is set twice`) {
		t.Errorf("twice: err = %v", err)
	}

	// Fee on metered (and free).
	for _, mode := range []string{"metered", "free"} {
		doc := "billing:\n  - {provider: up-a, mode: " + mode + ", monthly_fee_usd: 10}\n"
		if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), "monthly_fee_usd applies to subscription billing only") {
			t.Errorf("fee on %s: err = %v", mode, err)
		}
	}

	// Surplus and invalid modes refused.
	for _, doc := range []string{
		"providers:\n  - {name: up-a, kind: openai-compatible, billing: surplus}\n",
		"billing:\n  - {provider: up-a, mode: surplus}\n",
		"billing:\n  - {provider: up-a, mode: bogus}\n",
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("Parse(%q) accepted invalid mode", doc)
		}
	}

	// Invalid price_as format refused.
	for _, bad := range []string{"gpt-x1", "/gpt-x1", "openai/"} {
		doc := "price_as:\n  - {provider: up-a, model: m1, price_as: " + bad + "}\n"
		if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), `price_as must be "<source>/<model>"`) {
			t.Errorf("bad price_as %q: err = %v", bad, err)
		}
	}

	// Unknown provider refused by Plan.
	w := populated()
	doc := mustParse(t, "billing:\n  - {provider: nope, mode: free}\n")
	if _, err := w.service().Plan(context.Background(), doc, nil, false); err == nil || !strings.Contains(err.Error(), `provider "nope" is not a provider or a subscription provider`) {
		t.Errorf("unknown provider: err = %v", err)
	}
}

func TestPlanBilling(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	fee := 20.0
	doc.Billing = []FileBilling{{Provider: "codex", Mode: "subscription", MonthlyFeeUSD: &fee}}

	// Stored none, file codex fee 20 -> one change.
	changes, err := w.service().Plan(context.Background(), doc, nil, true)
	want := []Change{{Op: "update", Kind: "billing", Name: "codex", Fields: []string{"monthly_fee_usd"}}}
	if err != nil || !reflect.DeepEqual(changes, want) {
		t.Fatalf("stored none vs fee 20: %+v, %v; want %+v", changes, err, want)
	}

	// Equal -> none.
	w.billings["codex"] = store.Billing{Provider: "codex", Mode: "subscription", MonthlyFeeUSD: &fee}
	if changes, err := w.service().Plan(context.Background(), doc, nil, true); err != nil || len(changes) != 0 {
		t.Errorf("equal: %+v, %v", changes, err)
	}

	// Prune -> reset.
	doc.Billing = nil
	changes, err = w.service().Plan(context.Background(), doc, nil, true)
	if err != nil || !reflect.DeepEqual(changes, want) {
		t.Errorf("prune resets: %+v, %v; want %+v", changes, err, want)
	}
	if changes, err := w.service().Plan(context.Background(), doc, nil, false); err != nil || len(changes) != 0 {
		t.Errorf("without prune omitted provider is kept: %+v, %v", changes, err)
	}

	// providers[].billing free -> mode change.
	doc.Providers[1].Billing = "free" // up-a
	changes, err = w.service().Plan(context.Background(), doc, nil, false)
	wantUpA := []Change{{Op: "update", Kind: "billing", Name: "up-a", Fields: []string{"mode"}}}
	if err != nil || !reflect.DeepEqual(changes, wantUpA) {
		t.Errorf("up-a free: %+v, %v; want %+v", changes, err, wantUpA)
	}
}

func TestPlanPriceAs(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	doc.PriceAs = []FilePriceAs{{Provider: "up-a", Model: "m1", PriceAs: "openai/gpt-x1"}}

	changes, err := w.service().Plan(context.Background(), doc, nil, true)
	wantCreate := []Change{{Op: "create", Kind: "price_override", Name: "up-a/m1", Fields: []string{}}}
	if err != nil || !reflect.DeepEqual(changes, wantCreate) {
		t.Fatalf("create price_as: %+v, %v; want %+v", changes, err, wantCreate)
	}

	w.overrides[overrideKey{"up-a", "m1"}] = store.PriceOverride{Provider: "up-a", Model: "m1", PriceAs: "openai/gpt-x1"}
	if changes, err := w.service().Plan(context.Background(), doc, nil, true); err != nil || len(changes) != 0 {
		t.Errorf("equal price_as: %+v, %v", changes, err)
	}

	doc.PriceAs[0].PriceAs = "anthropic/claude-x"
	changes, err = w.service().Plan(context.Background(), doc, nil, true)
	wantUpdate := []Change{{Op: "update", Kind: "price_override", Name: "up-a/m1", Fields: []string{"price_as"}}}
	if err != nil || !reflect.DeepEqual(changes, wantUpdate) {
		t.Errorf("update price_as: %+v, %v; want %+v", changes, err, wantUpdate)
	}

	doc.PriceAs = nil
	changes, err = w.service().Plan(context.Background(), doc, nil, true)
	wantDelete := []Change{{Op: "delete", Kind: "price_override", Name: "up-a/m1", Fields: []string{}}}
	if err != nil || !reflect.DeepEqual(changes, wantDelete) {
		t.Errorf("prune price_as: %+v, %v; want %+v", changes, err, wantDelete)
	}
	if changes, err := w.service().Plan(context.Background(), doc, nil, false); err != nil || len(changes) != 0 {
		t.Errorf("without prune omitted price_as is kept: %+v, %v", changes, err)
	}
}

func TestApplyBillingInBatch(t *testing.T) {
	w := populated()
	doc, _ := exportDoc(t, w)
	fee := 20.0
	doc.Providers[1].Billing = "free"
	doc.Billing = []FileBilling{{Provider: "codex", Mode: "subscription", MonthlyFeeUSD: &fee}}
	doc.PriceAs = []FilePriceAs{{Provider: "up-a", Model: "m1", PriceAs: "openai/gpt-x1"}}
	doc.Keys = doc.Keys[:2] // prune deletes "off" after billing & price_as writes
	w.failOn = "delete key off"

	if _, err := w.service().Apply(context.Background(), doc, nil, true); err == nil {
		t.Fatal("Apply succeeded despite failure")
	}
	if len(w.billings) != 0 || len(w.overrides) != 0 {
		t.Errorf("after failed apply: billings %+v, overrides %+v; want rolled back", w.billings, w.overrides)
	}

	w.failOn = ""
	if _, err := w.service().Apply(context.Background(), doc, nil, true); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := w.billings["up-a"]; got.Mode != "free" || got.MonthlyFeeUSD != nil {
		t.Errorf("up-a billing = %+v, want free", got)
	}
	if got := w.billings["codex"]; got.Mode != "subscription" || got.MonthlyFeeUSD == nil || *got.MonthlyFeeUSD != 20 {
		t.Errorf("codex billing = %+v, want subscription/20", got)
	}
	if got := w.overrides[overrideKey{"up-a", "m1"}]; got.PriceAs != "openai/gpt-x1" {
		t.Errorf("override = %+v", got)
	}
}

func TestExportBilling(t *testing.T) {
	w := populated()
	fee := 20.0
	w.billings["up-a"] = store.Billing{Provider: "up-a", Mode: "free"}
	w.billings["codex"] = store.Billing{Provider: "codex", Mode: "subscription", MonthlyFeeUSD: &fee}
	w.overrides[overrideKey{"up-a", "z-model"}] = store.PriceOverride{Provider: "up-a", Model: "z-model", PriceAs: "openai/gpt-x2"}
	w.overrides[overrideKey{"openrouter", "a-model"}] = store.PriceOverride{Provider: "openrouter", Model: "a-model", PriceAs: "openai/gpt-x1"}

	doc, b := exportDoc(t, w)
	if doc.Providers[0].Name != "openrouter" || doc.Providers[0].Billing != "" {
		t.Errorf("openrouter billing = %q, want empty", doc.Providers[0].Billing)
	}
	if doc.Providers[1].Name != "up-a" || doc.Providers[1].Billing != "free" {
		t.Errorf("up-a billing = %q, want free", doc.Providers[1].Billing)
	}
	if len(doc.Billing) != 1 || doc.Billing[0].Provider != "codex" || doc.Billing[0].Mode != "subscription" ||
		doc.Billing[0].MonthlyFeeUSD == nil || *doc.Billing[0].MonthlyFeeUSD != 20 {
		t.Errorf("doc.Billing = %+v, want codex subscription/20 only", doc.Billing)
	}
	wantPA := []FilePriceAs{
		{Provider: "openrouter", Model: "a-model", PriceAs: "openai/gpt-x1"},
		{Provider: "up-a", Model: "z-model", PriceAs: "openai/gpt-x2"},
	}
	if !reflect.DeepEqual(doc.PriceAs, wantPA) {
		t.Errorf("doc.PriceAs = %+v, want %+v", doc.PriceAs, wantPA)
	}
	if err := checkSchema(b); err != nil {
		t.Errorf("schema: %v", err)
	}
	if changes, err := w.service().Plan(context.Background(), doc, nil, true); err != nil || len(changes) != 0 {
		t.Errorf("round-trip plan = %+v, %v; want no changes", changes, err)
	}
}

func TestPlanSurplusChange(t *testing.T) {
	w := populated()
	floor30 := 30
	w.providers["sp"] = Provider{
		Name: "sp", Kind: "surplus", MinDiscount: &floor30, ZDR: false,
		Keys: []ProviderKey{{Name: "main", Value: "sk-sp"}},
	}

	doc, _ := exportDoc(t, w)
	// Same min_discount -> no change.
	if changes, err := w.service().Plan(context.Background(), doc, nil, true); err != nil || len(changes) != 0 {
		t.Fatalf("same floor plan = %+v, %v; want empty", changes, err)
	}

	// min_discount 30 -> 40 is an update.
	floor40 := 40
	for i := range doc.Providers {
		if doc.Providers[i].Name == "sp" {
			doc.Providers[i].MinDiscount = &floor40
		}
	}
	changes, err := w.service().Plan(context.Background(), doc, nil, true)
	want := []Change{{Op: "update", Kind: "provider", Name: "sp", Fields: []string{"min_discount"}}}
	if err != nil || !reflect.DeepEqual(changes, want) {
		t.Fatalf("30->40 plan = %+v, %v; want %+v", changes, err, want)
	}

	// omitted vs 0 is no change.
	w.providers["sp"] = Provider{
		Name: "sp", Kind: "surplus", MinDiscount: nil, ZDR: false,
		Keys: []ProviderKey{{Name: "main", Value: "sk-sp"}},
	}
	zero := 0
	for i := range doc.Providers {
		if doc.Providers[i].Name == "sp" {
			doc.Providers[i].MinDiscount = &zero
		}
	}
	if changes, err := w.service().Plan(context.Background(), doc, nil, true); err != nil || len(changes) != 0 {
		t.Fatalf("nil vs 0 plan = %+v, %v; want no change", changes, err)
	}

	// zdr false -> true is an update.
	for i := range doc.Providers {
		if doc.Providers[i].Name == "sp" {
			doc.Providers[i].MinDiscount = nil
			doc.Providers[i].ZDR = true
		}
	}
	changes, err = w.service().Plan(context.Background(), doc, nil, true)
	wantZDR := []Change{{Op: "update", Kind: "provider", Name: "sp", Fields: []string{"zdr"}}}
	if err != nil || !reflect.DeepEqual(changes, wantZDR) {
		t.Fatalf("zdr plan = %+v, %v; want %+v", changes, err, wantZDR)
	}
}

func TestExportSurplus(t *testing.T) {
	w := populated()
	floor30 := 30
	w.providers["sp-floored"] = Provider{
		Name: "sp-floored", Kind: "surplus", MinDiscount: &floor30, ZDR: true,
		Keys: []ProviderKey{{Name: "main", Value: "sk-sp-1"}},
	}
	w.providers["sp-plain"] = Provider{
		Name: "sp-plain", Kind: "surplus", MinDiscount: nil, ZDR: false,
		Keys: []ProviderKey{{Name: "main", Value: "sk-sp-2"}},
	}

	doc, raw := exportDoc(t, w)
	if err := checkSchema(raw); err != nil {
		t.Fatalf("schema: %v", err)
	}

	byName := map[string]FileProvider{}
	for _, p := range doc.Providers {
		byName[p.Name] = p
	}
	floored := byName["sp-floored"]
	if floored.Kind != "surplus" || floored.MinDiscount == nil || *floored.MinDiscount != 30 || !floored.ZDR || floored.BaseURL != "" || floored.Billing != "" {
		t.Errorf("sp-floored = %+v", floored)
	}
	plain := byName["sp-plain"]
	if plain.Kind != "surplus" || plain.MinDiscount != nil || plain.ZDR || plain.BaseURL != "" || plain.Billing != "" {
		t.Errorf("sp-plain = %+v", plain)
	}
	yamlText := string(raw)
	if strings.Contains(yamlText, "base_url: \"\"") {
		t.Errorf("exported YAML has empty base_url:\n%s", yamlText)
	}
}

func TestPlanCostMix(t *testing.T) {
	w := populated()
	w.aliases["cheap"] = alias.Alias{
		Name: "cheap", Kind: alias.KindChat, Members: members("up-a/m1"), Strategy: alias.StrategyCost,
	}
	doc, _ := exportDoc(t, w)
	for i := range doc.Aliases {
		if doc.Aliases[i].Name == "cheap" {
			doc.Aliases[i].CostMix = &alias.CostMix{In: 1}
		}
	}
	changes, err := w.service().Plan(context.Background(), doc, nil, true)
	want := []Change{{Op: "update", Kind: "alias", Name: "cheap", Fields: []string{"cost_mix"}}}
	if err != nil || !reflect.DeepEqual(changes, want) {
		t.Fatalf("nil -> {in:1} plan = %+v, %v; want %+v", changes, err, want)
	}
	if _, err := w.service().Apply(context.Background(), doc, nil, true); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if again, err := w.service().Plan(context.Background(), doc, nil, true); err != nil || len(again) != 0 {
		t.Errorf("equal cost_mix plan = %+v, %v; want empty", again, err)
	}

	// Clearing cost_mix in the file plans an update back to nil.
	for i := range doc.Aliases {
		if doc.Aliases[i].Name == "cheap" {
			doc.Aliases[i].CostMix = nil
		}
	}
	changes, err = w.service().Plan(context.Background(), doc, nil, true)
	if err != nil || !reflect.DeepEqual(changes, want) {
		t.Fatalf("{in:1} -> nil plan = %+v, %v; want %+v", changes, err, want)
	}
}

func TestExportCostMix(t *testing.T) {
	w := populated()
	mix := alias.CostMix{In: 0.7, Out: 0.1, Cache: 0.2}
	w.aliases["with-mix"] = alias.Alias{
		Name: "with-mix", Kind: alias.KindChat, Members: members("up-a/m1"), Strategy: alias.StrategyCost, CostMix: &mix,
	}
	w.aliases["no-mix"] = alias.Alias{
		Name: "no-mix", Kind: alias.KindChat, Members: members("up-a/m1"), Strategy: alias.StrategyCost,
	}
	doc, raw := exportDoc(t, w)
	byName := map[string]FileAlias{}
	for _, a := range doc.Aliases {
		byName[a.Name] = a
	}
	if got := byName["with-mix"].CostMix; got == nil || *got != mix {
		t.Errorf("with-mix CostMix = %+v, want %+v", got, mix)
	}
	if got := byName["no-mix"].CostMix; got != nil {
		t.Errorf("no-mix CostMix = %+v, want nil", got)
	}
	if !strings.Contains(string(raw), "cost_mix:") {
		t.Errorf("exported YAML omits cost_mix for with-mix:\n%s", raw)
	}
	// Ensure no-mix alias block doesn't contain cost_mix.
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if strings.Contains(line, "name: no-mix") {
			block := strings.Join(lines[i:min(len(lines), i+6)], "\n")
			if strings.Contains(block, "cost_mix") {
				t.Errorf("no-mix block unexpectedly contains cost_mix:\n%s", block)
			}
		}
	}
}

func TestPlanAndExportKeyRouting(t *testing.T) {
	w := newWorld()
	w.providers["rand-p"] = Provider{
		Name: "rand-p", Kind: "openai-compatible", BaseURL: "http://u/1", KeyStrategy: alias.StrategyRandom,
		Keys: []ProviderKey{{Name: "main", Value: "sk-1"}},
	}
	w.providers["prio-p"] = Provider{
		Name: "prio-p", Kind: "openai-compatible", BaseURL: "http://u/2", KeyStrategy: alias.StrategyP2C,
		Keys: []ProviderKey{{Name: "a", Value: "sk-a", Priority: new(3)}, {Name: "b", Value: "sk-b"}},
	}

	doc, raw := exportDoc(t, w)
	yamlText := string(raw)
	byName := map[string]FileProvider{}
	for _, p := range doc.Providers {
		byName[p.Name] = p
	}
	if byName["rand-p"].KeyStrategy != "" {
		t.Errorf("random provider exported key_strategy = %q, want omitted", byName["rand-p"].KeyStrategy)
	}
	if byName["prio-p"].KeyStrategy != "p2c" {
		t.Errorf("p2c provider exported key_strategy = %q, want p2c", byName["prio-p"].KeyStrategy)
	}
	if got := byName["prio-p"].Keys; got[0].Priority == nil || *got[0].Priority != 3 || got[1].Priority != nil {
		t.Errorf("prio-p keys = %+v, want a=3 b=nil", got)
	}
	// Ensure rand-p block omits key_strategy and priority.
	lines := strings.Split(yamlText, "\n")
	for i, line := range lines {
		if strings.Contains(line, "name: rand-p") {
			block := strings.Join(lines[i:min(len(lines), i+6)], "\n")
			if strings.Contains(block, "key_strategy") || strings.Contains(block, "priority") {
				t.Errorf("rand-p block unexpectedly contains key_strategy/priority:\n%s", block)
			}
		}
	}

	// Changing priority produces one provider update and Apply persists it.
	for i := range doc.Providers {
		if doc.Providers[i].Name == "prio-p" {
			doc.Providers[i].Keys[1].Priority = new(1)
		}
	}
	changes, err := w.service().Plan(context.Background(), doc, nil, true)
	want := []Change{{Op: "update", Kind: "provider", Name: "prio-p", Fields: []string{"keys"}}}
	if err != nil || !reflect.DeepEqual(changes, want) {
		t.Fatalf("Plan = %+v, %v; want %+v", changes, err, want)
	}
	if _, err := w.service().Apply(context.Background(), doc, nil, true); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if again, err := w.service().Plan(context.Background(), doc, nil, true); err != nil || len(again) != 0 {
		t.Errorf("Plan after apply = %+v, %v; want empty", again, err)
	}
}

func TestPlanAndExportAttemptTimeout(t *testing.T) {
	w := populated()
	w.aliases["quick"] = alias.Alias{Name: "quick", Kind: alias.KindChat, Members: members("up-a/m1"), Strategy: alias.StrategyPriority}
	doc, _ := exportDoc(t, w)
	i := slices.IndexFunc(doc.Aliases, func(a FileAlias) bool { return a.Name == "quick" })
	doc.Aliases[i].AttemptTimeoutSeconds = 30
	changes, err := w.service().Plan(context.Background(), doc, nil, true)
	want := []Change{{Op: "update", Kind: "alias", Name: "quick", Fields: []string{"attempt_timeout_seconds"}}}
	if err != nil || !reflect.DeepEqual(changes, want) {
		t.Fatalf("plan = %+v, %v; want %+v", changes, err, want)
	}
	if _, err := w.service().Apply(context.Background(), doc, nil, true); err != nil {
		t.Fatal(err)
	}
	if again, _ := exportDoc(t, w); again.Aliases[i].AttemptTimeoutSeconds != 30 {
		t.Errorf("exported = %+v, want 30 s", again.Aliases[i])
	}
	doc.Aliases[i].AttemptTimeoutSeconds = 301
	if err := doc.Validate(); err == nil || !strings.Contains(err.Error(), "attempt_timeout_seconds") {
		t.Errorf("Validate(301) = %v", err)
	}
}
