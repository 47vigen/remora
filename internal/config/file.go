package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/engine/cliproxyapi"
)

// File is the one remora.yaml format: the providers, aliases and client keys `remora apply -f` makes the store
// match. Plan 05 extends it (export, diff, a JSON Schema) without a second set of types.
type File struct {
	Version   int            `yaml:"version,omitempty"` // 1; 0 is read as 1
	Providers []FileProvider `yaml:"providers"`
	Aliases   []FileAlias    `yaml:"aliases"`
	Keys      []FileKey      `yaml:"keys"`
	// AccountStrategies is the routing strategy per subscription provider; an omitted provider is round-robin.
	AccountStrategies map[string]string `yaml:"account_strategies,omitempty"`
	Billing           []FileBilling     `yaml:"billing,omitempty"`
	PriceAs           []FilePriceAs     `yaml:"price_as,omitempty"`
}

// FileProvider is an upstream provider and its keys.
type FileProvider struct {
	Name                string          `yaml:"name"`
	Kind                string          `yaml:"kind"`           // builtin | openai-compatible | typesafe-compatible | soniox | surplus
	Type                string          `yaml:"type,omitempty"` // builtin only, e.g. openrouter
	BaseURL             string          `yaml:"base_url,omitempty"`
	AllowPrivateNetwork bool            `yaml:"allow_private_network,omitempty"`
	MinDiscount         *int            `yaml:"min_discount,omitempty"`
	ZDR                 bool            `yaml:"zdr,omitempty"`
	Billing             string          `yaml:"billing,omitempty"` // metered | free | surplus; omitted = default
	KeyStrategy         string          `yaml:"key_strategy,omitempty"`
	Keys                []FileSecretKey `yaml:"keys"`
}

// FileBilling sets a provider's billing mode and optional monthly subscription fee.
type FileBilling struct {
	Provider      string   `yaml:"provider"`
	Mode          string   `yaml:"mode"`
	MonthlyFeeUSD *float64 `yaml:"monthly_fee_usd,omitempty"`
}

// FilePriceAs maps a provider's model to a "<source>/<model>" entry in the price catalogue.
type FilePriceAs struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	PriceAs  string `yaml:"price_as"`
}

// FileSecretKey is one provider key. Value must be "env:NAME": a secret never sits in the file.
type FileSecretKey struct {
	Name     string `yaml:"name"`
	Value    string `yaml:"value"`
	Priority *int   `yaml:"priority,omitempty"`
}

// FileAlias is an alias and its ordered members (aliases or "<provider>/<model>").
type FileAlias struct {
	Name          string         `yaml:"name"`
	Kind          string         `yaml:"kind"`
	Members       []string       `yaml:"members"`
	Capabilities  []string       `yaml:"capabilities,omitempty"`
	ContextWindow int            `yaml:"context_window,omitempty"`
	Strategy      string         `yaml:"strategy,omitempty"` // one of alias.AliasStrategies; omitted is priority
	CostMix       *alias.CostMix `yaml:"cost_mix,omitempty"`

	AttemptTimeoutSeconds int `yaml:"attempt_timeout_seconds,omitempty"`
}

// FileKey is a client key. Value is "env:NAME"; when it is omitted on a new key, apply generates one and prints it
// once.
type FileKey struct {
	Name    string   `yaml:"name"`
	Value   string   `yaml:"value,omitempty"`
	Allow   []string `yaml:"allow"`
	Enabled *bool    `yaml:"enabled,omitempty"` // default true
}

// Provider kinds a file may name.
var providerKinds = []string{"builtin", "openai-compatible", "typesafe-compatible", "soniox", "surplus"}

// Alias kinds a file may name.
var aliasKinds = []alias.Kind{alias.KindChat, alias.KindEmbeddings, alias.KindTranscription, alias.KindDecisions}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Parse decodes a remora.yaml and validates it, against Validate's rules and the published JSON Schema
// (api/remora.schema.json). An unknown field is an error naming its line and field; every other error names the
// field's path, such as "keys[0].value". An empty document is an empty File.
func Parse(b []byte) (File, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var f File
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return File{}, fmt.Errorf("remora.yaml: %w", err)
	}
	// The file is the whole truth, so a second document must not be ignored silently.
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return File{}, errors.New("remora.yaml: more than one YAML document; put everything in one")
	}
	if err := f.Validate(); err != nil {
		return File{}, err
	}
	if err := checkSchema(b); err != nil {
		return File{}, err
	}
	return f, nil
}

// SecretRef returns NAME for a value "env:NAME", and "" with an error naming the expected form otherwise.
func SecretRef(v string) (string, error) {
	name, ok := strings.CutPrefix(v, "env:")
	if !ok {
		return "", errors.New(`want "env:NAME" (secrets are read from the environment, never written in the file)`)
	}
	if !envName.MatchString(name) {
		return "", fmt.Errorf("%q is not an environment variable name", name)
	}
	return name, nil
}

// Validate checks what can be checked without the store or the environment. Each error names the field's path.
func (f File) Validate() error {
	if f.Version != 0 && f.Version != 1 {
		return fmt.Errorf("remora.yaml: version: %d is not supported, want 1", f.Version)
	}
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("remora.yaml: "+format, args...))
	}

	providers := map[string]bool{}
	providerKindsMap := map[string]string{}
	providerBilling := map[string]bool{}
	for i, p := range f.Providers {
		at := fmt.Sprintf("providers[%d]", i)
		switch {
		case p.Name == "":
			fail("%s.name: required", at)
		case providers[p.Name]:
			fail("%s.name: %q is listed twice", at, p.Name)
		}
		providers[p.Name] = true
		providerKindsMap[p.Name] = p.Kind
		switch {
		case !slices.Contains(providerKinds, p.Kind):
			fail("%s.kind: %q is not one of %s", at, p.Kind, strings.Join(providerKinds, ", "))
		case p.Kind == "builtin" && p.Type == "":
			fail("%s.type: required for kind builtin", at)
		case p.Kind != "builtin" && p.Type != "":
			fail("%s.type: only kind builtin takes a type", at)
		case p.Kind == "surplus" && p.BaseURL != "":
			fail("%s.base_url: a surplus provider takes no base_url; its address is fixed", at)
		}
		if p.MinDiscount != nil {
			if p.Kind != "surplus" {
				fail("%s.min_discount: min_discount is only for surplus providers", at)
			} else if *p.MinDiscount < 0 || *p.MinDiscount > 100 {
				fail("%s.min_discount: must be between 0 and 100", at)
			}
		}
		if p.ZDR && p.Kind != "surplus" {
			fail("%s.zdr: zdr is only for surplus providers", at)
		}
		if p.KeyStrategy != "" && !alias.Strategy(p.KeyStrategy).Valid() {
			fail("%s.key_strategy: %q is not one of priority, fill-first, round-robin, random, p2c, least-used", at, p.KeyStrategy)
		}
		if p.Billing != "" {
			if p.Billing == "surplus" {
				if p.Kind != "surplus" {
					fail("%s.billing: %q is not one of metered, free", at, p.Billing)
				}
			} else if p.Billing != "metered" && p.Billing != "free" {
				fail("%s.billing: %q is not one of metered, free", at, p.Billing)
			}
			if p.Name != "" {
				providerBilling[p.Name] = true
			}
		}
		keys := map[string]bool{}
		for j, k := range p.Keys {
			kat := fmt.Sprintf("%s.keys[%d]", at, j)
			switch {
			case k.Name == "":
				fail("%s.name: required", kat)
			case keys[k.Name]:
				fail("%s.name: %q is listed twice", kat, k.Name)
			}
			keys[k.Name] = true
			if _, err := SecretRef(k.Value); err != nil {
				fail("%s.value: %w", kat, err)
			}
			if k.Priority != nil && *k.Priority < 0 {
				fail("%s.priority: must not be negative", kat)
			}
		}
	}

	aliases := map[string]bool{}
	for i, a := range f.Aliases {
		at := fmt.Sprintf("aliases[%d]", i)
		if err := alias.ValidName(a.Name); err != nil {
			fail("%s.name: %w", at, err)
		} else if aliases[a.Name] {
			fail("%s.name: %q is listed twice", at, a.Name)
		}
		aliases[a.Name] = true
		if !slices.Contains(aliasKinds, alias.Kind(a.Kind)) {
			fail("%s.kind: %q is not one of chat, embeddings, transcription, decisions", at, a.Kind)
		}
		if len(a.Members) == 0 {
			fail("%s.members: at least one member is required", at)
		}
		for j, m := range a.Members {
			if m == "" {
				fail("%s.members[%d]: empty", at, j)
			} else if err := alias.CheckThinking(m, cliproxyapi.IsSubscription); err != nil {
				fail("%s.members[%d]: %w", at, j, err)
			}
		}
		if a.ContextWindow < 0 {
			fail("%s.context_window: must not be negative", at)
		}
		st := cmp.Or(alias.Strategy(a.Strategy), alias.StrategyPriority)
		if a.Strategy != "" && !st.ValidForAlias() {
			fail("%s.strategy: %q is not one of priority, fill-first, round-robin, random, p2c, least-used, cost", at, a.Strategy)
		}
		if a.CostMix != nil {
			if st != alias.StrategyCost {
				fail("%s.cost_mix: cost_mix applies only to strategy cost", at)
			} else if !a.CostMix.Valid() {
				fail("%s.cost_mix: shares must be ≥ 0 and add up to more than 0", at)
			}
		}
		if err := alias.CheckAttemptTimeout(alias.Kind(a.Kind), a.AttemptTimeoutSeconds); err != nil {
			fail("%s: %w", at, err)
		}
	}

	for _, p := range slices.Sorted(maps.Keys(f.AccountStrategies)) {
		switch st := f.AccountStrategies[p]; {
		case !cliproxyapi.IsSubscription(p):
			fail("account_strategies.%s: %q is not a subscription provider", p, p)
		case !alias.Strategy(st).Valid():
			fail("account_strategies.%s: %q is not one of priority, fill-first, round-robin, random, p2c, least-used", p, st)
		}
	}

	seenBilling := map[string]bool{}
	for i, b := range f.Billing {
		at := fmt.Sprintf("billing[%d]", i)
		switch {
		case b.Provider == "":
			fail("%s.provider: required", at)
		case providerBilling[b.Provider] || seenBilling[b.Provider]:
			fail("%s.provider: billing for %q is set twice", at, b.Provider)
		}
		seenBilling[b.Provider] = true
		switch b.Mode {
		case "metered", "subscription", "free":
		case "surplus":
			if providerKindsMap[b.Provider] != "surplus" {
				fail("%s.mode: mode must be one of metered, subscription, free; got %q", at, b.Mode)
			}
		default:
			fail("%s.mode: mode must be one of metered, subscription, free; got %q", at, b.Mode)
		}
		if b.MonthlyFeeUSD != nil {
			if b.Mode != "subscription" {
				fail("%s.monthly_fee_usd: monthly_fee_usd applies to subscription billing only", at)
			} else if math.IsNaN(*b.MonthlyFeeUSD) || math.IsInf(*b.MonthlyFeeUSD, 0) || *b.MonthlyFeeUSD < 0 {
				fail("%s.monthly_fee_usd: monthly_fee_usd must be non-negative", at)
			}
		}
	}

	type overrideKey struct{ provider, model string }
	seenOverrides := map[overrideKey]bool{}
	for i, pa := range f.PriceAs {
		at := fmt.Sprintf("price_as[%d]", i)
		if strings.TrimSpace(pa.Provider) == "" {
			fail("%s.provider: required", at)
		}
		if strings.TrimSpace(pa.Model) == "" {
			fail("%s.model: required", at)
		}
		src, mod, ok := strings.Cut(pa.PriceAs, "/")
		if !ok || strings.TrimSpace(src) == "" || strings.TrimSpace(mod) == "" {
			fail("%s.price_as: price_as must be \"<source>/<model>\"; got %q", at, pa.PriceAs)
		}
		k := overrideKey{pa.Provider, pa.Model}
		if seenOverrides[k] {
			fail("%s: duplicate price override for %s/%s", at, pa.Provider, pa.Model)
		}
		seenOverrides[k] = true
	}

	clients := map[string]bool{}
	for i, k := range f.Keys {
		at := fmt.Sprintf("keys[%d]", i)
		switch {
		case k.Name == "":
			fail("%s.name: required", at)
		case clients[k.Name]:
			fail("%s.name: %q is listed twice", at, k.Name)
		}
		clients[k.Name] = true
		if k.Value != "" {
			if _, err := SecretRef(k.Value); err != nil {
				fail("%s.value: %w", at, err)
			}
		}
	}
	return errors.Join(errs...)
}
