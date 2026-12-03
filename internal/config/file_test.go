package config

import (
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/47vigen/remora/internal/alias"
)

func TestParse(t *testing.T) {
	src := `
version: 1
providers:
  - name: up-a
    kind: openai-compatible
    base_url: http://fakes:9090/u/a
    allow_private_network: true
    keys: [{name: main, value: env:E2E_UPSTREAM_KEY}]
  - {name: router, kind: builtin, type: openrouter, keys: [{name: k1, value: env:OR_KEY}]}
aliases:
  - {name: memory/fast, kind: chat, members: [inner, up-c/m1], capabilities: [tools], context_window: 131072, strategy: round-robin}
keys:
  - {name: full, value: env:E2E_KEY_FULL, allow: ["*"]}
  - {name: off, allow: ["*"], enabled: false}
`
	got, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	off := false
	want := File{
		Version: 1,
		Providers: []FileProvider{
			{
				Name: "up-a", Kind: "openai-compatible", BaseURL: "http://fakes:9090/u/a", AllowPrivateNetwork: true,
				Keys: []FileSecretKey{{Name: "main", Value: "env:E2E_UPSTREAM_KEY"}},
			},
			{Name: "router", Kind: "builtin", Type: "openrouter", Keys: []FileSecretKey{{Name: "k1", Value: "env:OR_KEY"}}},
		},
		Aliases: []FileAlias{{
			Name: "memory/fast", Kind: "chat", Members: []string{"inner", "up-c/m1"},
			Capabilities: []string{"tools"}, ContextWindow: 131072, Strategy: "round-robin",
		}},
		Keys: []FileKey{
			{Name: "full", Value: "env:E2E_KEY_FULL", Allow: []string{"*"}},
			{Name: "off", Allow: []string{"*"}, Enabled: &off},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Parse =\n %+v\nwant\n %+v", got, want)
	}

	if f, err := Parse(nil); err != nil || !reflect.DeepEqual(f, File{}) {
		t.Errorf("Parse(empty) = (%+v, %v), want an empty file", f, err)
	}
}

func TestParse_Errors(t *testing.T) {
	base := "providers:\n  - {name: up-a, kind: openai-compatible, keys: [{name: main, value: env:K}]}\n"
	tests := []struct {
		name  string
		src   string
		wants []string
	}{
		{"unknown top-level field", "provider: []\n", []string{"provider"}},
		{"unknown nested field", "providers:\n  - {name: up-a, kind: builtin, type: openai, colour: red}\n", []string{"colour", "line 2"}},
		{"unknown key field", "keys:\n  - {name: a, allow: ['*'], secret: x}\n", []string{"secret"}},
		{"version", "version: 2\n", []string{"version", "2"}},
		{"not yaml", "providers: [\n", []string{"remora.yaml"}},
		{"literal secret", strings.Replace(base, "env:K", "sk-literal", 1), []string{"providers[0].keys[0].value", "env:"}},
		{"empty env name", strings.Replace(base, "env:K", "env:", 1), []string{"providers[0].keys[0].value"}},
		{"bad kind", strings.Replace(base, "openai-compatible", "magic", 1), []string{"providers[0].kind", "magic"}},
		{"builtin without type", "providers:\n  - {name: x, kind: builtin}\n", []string{"providers[0].type"}},
		{"type on custom", "providers:\n  - {name: x, kind: openai-compatible, type: openai}\n", []string{"providers[0].type"}},
		{"duplicate provider", base + "  - {name: up-a, kind: openai-compatible}\n", []string{"providers[1].name", "up-a"}},
		{"duplicate provider key", "providers:\n  - {name: p, kind: openai-compatible, keys: [{name: a, value: env:A}, {name: a, value: env:B}]}\n", []string{"providers[0].keys[1].name"}},
		{"missing provider name", "providers:\n  - {kind: openai-compatible}\n", []string{"providers[0].name"}},
		{"bad alias kind", "aliases:\n  - {name: a, kind: video, members: [p/m]}\n", []string{"aliases[0].kind", "video"}},
		{"bad alias name", "aliases:\n  - {name: -a, kind: chat, members: [p/m]}\n", []string{"aliases[0].name"}},
		{"alias without members", "aliases:\n  - {name: a, kind: chat}\n", []string{"aliases[0].members"}},
		{"negative context", "aliases:\n  - {name: a, kind: chat, members: [p/m], context_window: -1}\n", []string{"aliases[0].context_window"}},
		{"bad strategy", "aliases:\n  - {name: a, kind: chat, members: [p/m], strategy: fallback}\n", []string{`aliases[0].strategy: "fallback" is not one of priority, fill-first, round-robin, random, p2c, least-used, cost`}},
		{"thinking on an api-key member", "aliases:\n  - {name: a, kind: chat, members: [up-a/m1(low)]}\n", []string{"aliases[0].members[0]", "subscription models"}},
		{"unknown thinking level", "aliases:\n  - {name: a, kind: chat, members: [antigravity/x(extreme)]}\n", []string{"aliases[0].members[0]", "extreme"}},
		{"duplicate alias", "aliases:\n  - {name: a, kind: chat, members: [p/m]}\n  - {name: a, kind: chat, members: [p/m]}\n", []string{"aliases[1].name"}},
		{"literal client key", "keys:\n  - {name: a, value: sk-x, allow: ['*']}\n", []string{"keys[0].value", "env:"}},
		{"duplicate client key", "keys:\n  - {name: a}\n  - {name: a}\n", []string{"keys[1].name"}},
		{"missing client key name", "keys:\n  - {allow: ['*']}\n", []string{"keys[0].name"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.src))
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tt.wants {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not mention %q", err, w)
				}
			}
		})
	}
}

func TestSecretRef(t *testing.T) {
	for in, want := range map[string]string{"env:A": "A", "env:E2E_KEY": "E2E_KEY", "env:": "", "A": "", "env:a b": ""} {
		if got, _ := SecretRef(in); got != want {
			t.Errorf("SecretRef(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseRejectsSecondDocument(t *testing.T) {
	src := "---\n---\nproviders:\n  - {name: up, kind: openai-compatible, base_url: \"http://up.test/v1\"}\n"
	if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "more than one YAML document") {
		t.Fatalf("Parse = %v, want the one-document error", err)
	}
}

func TestValidateStrategy(t *testing.T) {
	for _, st := range append([]string{""}, "priority", "fill-first", "round-robin", "random", "p2c", "least-used") {
		f := File{Aliases: []FileAlias{{Name: "a", Kind: "chat", Members: []string{"p/m"}, Strategy: st}}}
		if err := f.Validate(); err != nil {
			t.Errorf("strategy %q: %v", st, err)
		}
	}
	f := File{Aliases: []FileAlias{{Name: "a", Kind: "chat", Members: []string{"p/m"}, Strategy: "fallback"}}}
	if err := f.Validate(); err == nil || !strings.Contains(err.Error(), "aliases[0].strategy") {
		t.Errorf("strategy fallback: err = %v", err)
	}
}

func TestValidateAccountStrategies(t *testing.T) {
	if err := (File{AccountStrategies: map[string]string{"grok": "p2c"}}).Validate(); err != nil {
		t.Errorf("grok p2c: %v", err)
	}
	err := File{AccountStrategies: map[string]string{"xai": "p2c"}}.Validate()
	if err == nil || !strings.Contains(err.Error(), `account_strategies.xai: "xai" is not a subscription provider`) {
		t.Errorf("xai: err = %v", err)
	}
	err = File{AccountStrategies: map[string]string{"codex": "bogus"}}.Validate()
	if err == nil || !strings.Contains(err.Error(), `account_strategies.codex.strategy`) && !strings.Contains(err.Error(), `account_strategies.codex: "bogus" is not one of`) {
		t.Errorf("bogus: err = %v", err)
	}
	if _, err := Parse([]byte("account_strategies: {codex: least-used}\n")); err != nil {
		t.Errorf("Parse: %v", err)
	}
	if _, err := Parse([]byte("account_strategies: {codex: bogus}\n")); err == nil {
		t.Error("Parse accepted a bogus strategy")
	}
}

func TestValidateSurplusFile(t *testing.T) {
	okDocs := []string{
		"providers:\n  - {name: sp, kind: surplus, keys: [{name: main, value: env:SP_KEY}]}\n",
		"providers:\n  - {name: sp, kind: surplus, min_discount: 30, zdr: true, billing: surplus, keys: [{name: main, value: env:SP_KEY}]}\n",
		"providers:\n  - {name: sp, kind: surplus, min_discount: 0, zdr: false, keys: [{name: main, value: env:SP_KEY}]}\nbilling:\n  - {provider: sp, mode: surplus}\n",
	}
	for _, doc := range okDocs {
		if _, err := Parse([]byte(doc)); err != nil {
			t.Errorf("Parse(%q): %v", doc, err)
		}
	}

	badDocs := []struct {
		name string
		src  string
		want string
	}{
		{
			"surplus with base_url",
			"providers:\n  - {name: sp, kind: surplus, base_url: https://example.invalid/v1, keys: [{name: main, value: env:K}]}\n",
			"providers[0].base_url: a surplus provider takes no base_url; its address is fixed",
		},
		{
			"surplus with type",
			"providers:\n  - {name: sp, kind: surplus, type: openrouter, keys: [{name: main, value: env:K}]}\n",
			"providers[0].type",
		},
		{
			"min_discount 101",
			"providers:\n  - {name: sp, kind: surplus, min_discount: 101, keys: [{name: main, value: env:K}]}\n",
			"providers[0].min_discount",
		},
		{
			"min_discount -1",
			"providers:\n  - {name: sp, kind: surplus, min_discount: -1, keys: [{name: main, value: env:K}]}\n",
			"providers[0].min_discount",
		},
		{
			"min_discount on openai-compatible",
			"providers:\n  - {name: up, kind: openai-compatible, base_url: http://example.invalid/v1, min_discount: 20, keys: [{name: main, value: env:K}]}\n",
			"providers[0].min_discount: min_discount is only for surplus providers",
		},
		{
			"zdr on builtin",
			"providers:\n  - {name: or, kind: builtin, type: openrouter, zdr: true, keys: [{name: main, value: env:K}]}\n",
			"providers[0].zdr",
		},
	}
	for _, tc := range badDocs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.src))
			if err == nil {
				t.Fatal("Parse succeeded, want error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %q, want %q", err, tc.want)
			}
		})
	}
}

func TestValidateCostAlias(t *testing.T) {
	for _, doc := range []string{
		"aliases:\n  - {name: c, kind: chat, members: [p/m], strategy: cost}\n",
		"aliases:\n  - {name: c, kind: chat, members: [p/m], strategy: cost, cost_mix: {in: 0.7, out: 0.1, cache: 0.2}}\n",
		"aliases:\n  - {name: c, kind: chat, members: [p/m], strategy: cost, cost_mix: {in: 1}}\n",
	} {
		if _, err := Parse([]byte(doc)); err != nil {
			t.Errorf("Parse(%q): %v", doc, err)
		}
	}

	for _, tc := range []struct {
		name, src, want string
	}{
		{
			"cost_mix on priority",
			"aliases:\n  - {name: a, kind: chat, members: [p/m], strategy: priority, cost_mix: {in: 1, out: 0, cache: 0}}\n",
			"aliases[0].cost_mix: cost_mix applies only to strategy cost",
		},
		{
			"cost_mix on omitted strategy",
			"aliases:\n  - {name: a, kind: chat, members: [p/m], cost_mix: {in: 1, out: 0, cache: 0}}\n",
			"aliases[0].cost_mix: cost_mix applies only to strategy cost",
		},
		{
			"zero sum",
			"aliases:\n  - {name: a, kind: chat, members: [p/m], strategy: cost, cost_mix: {in: 0, out: 0, cache: 0}}\n",
			"aliases[0].cost_mix: shares must be ≥ 0 and add up to more than 0",
		},
		{
			"negative share",
			"aliases:\n  - {name: a, kind: chat, members: [p/m], strategy: cost, cost_mix: {in: -1, out: 1, cache: 0}}\n",
			"aliases[0].cost_mix: shares must be ≥ 0 and add up to more than 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Parse = %v, want %q", err, tc.want)
			}
		})
	}

	nanMix := File{Aliases: []FileAlias{{
		Name: "a", Kind: "chat", Members: []string{"p/m"}, Strategy: "cost",
		CostMix: &alias.CostMix{In: math.NaN(), Out: 1},
	}}}
	if err := nanMix.Validate(); err == nil || !strings.Contains(err.Error(), "aliases[0].cost_mix: shares must be ≥ 0 and add up to more than 0") {
		t.Errorf("NaN Validate = %v", err)
	}
}

func TestValidateAccountStrategiesRefusesCost(t *testing.T) {
	err := File{AccountStrategies: map[string]string{"codex": "cost"}}.Validate()
	if err == nil || !strings.Contains(err.Error(), `account_strategies.codex: "cost" is not one of priority, fill-first, round-robin, random, p2c, least-used`) {
		t.Errorf("Validate = %v", err)
	}
	if _, err := Parse([]byte("account_strategies: {codex: cost}\n")); err == nil {
		t.Error("Parse accepted cost for account_strategies")
	}
}

func TestValidateKeyRouting(t *testing.T) {
	for _, st := range []string{"priority", "fill-first", "round-robin", "random", "p2c", "least-used"} {
		doc := "providers:\n  - {name: p, kind: openai-compatible, base_url: http://u, key_strategy: " + st + ", keys: [{name: a, value: env:A, priority: 0}]}\n"
		if _, err := Parse([]byte(doc)); err != nil {
			t.Errorf("Parse(%s): %v", st, err)
		}
	}

	for _, tc := range []struct {
		name, doc, want string
	}{
		{
			"bad key_strategy",
			"providers:\n  - {name: p, kind: openai-compatible, base_url: http://u, key_strategy: bogus, keys: [{name: a, value: env:A}]}\n",
			`providers[0].key_strategy: "bogus" is not one of priority, fill-first, round-robin, random, p2c, least-used`,
		},
		{
			"cost key_strategy",
			"providers:\n  - {name: p, kind: openai-compatible, base_url: http://u, key_strategy: cost, keys: [{name: a, value: env:A}]}\n",
			`providers[0].key_strategy: "cost" is not one of priority, fill-first, round-robin, random, p2c, least-used`,
		},
		{
			"negative priority",
			"providers:\n  - {name: p, kind: openai-compatible, base_url: http://u, keys: [{name: a, value: env:A, priority: -1}]}\n",
			"providers[0].keys[0].priority",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Parse = %v, want %q", err, tc.want)
			}
		})
	}
}
