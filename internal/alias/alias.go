// Package alias holds remora's model aliases and compiles them into a flat chain of provider targets.
package alias

import (
	"errors"
	"fmt"
	"math"
	"slices"
)

// Kind is the kind of request an alias serves.
type Kind string

// Alias kinds.
const (
	KindChat          Kind = "chat"
	KindEmbeddings    Kind = "embeddings"
	KindTranscription Kind = "transcription"
	KindDecisions     Kind = "decisions"
)

// Strategy is how an alias picks the first member a request tries.
type Strategy string

// Routing strategies, the same six names at alias and account level, plus StrategyCost for aliases only. At alias
// level priority and fill-first behave the same: cooling already moves a request past a member that stopped answering.
const (
	StrategyPriority   Strategy = "priority"
	StrategyFillFirst  Strategy = "fill-first"
	StrategyRoundRobin Strategy = "round-robin"
	StrategyRandom     Strategy = "random"
	StrategyP2C        Strategy = "p2c"
	StrategyLeastUsed  Strategy = "least-used"
	StrategyCost       Strategy = "cost"
)

// Strategies lists the six routing strategies shared by aliases and account pools, in documentation order.
var Strategies = []Strategy{StrategyPriority, StrategyFillFirst, StrategyRoundRobin, StrategyRandom, StrategyP2C, StrategyLeastUsed}

// AliasStrategies lists every strategy an alias may use, in UI and documentation order.
var AliasStrategies = append(slices.Clone(Strategies), StrategyCost)

// Valid reports whether s is one of Strategies; "" is not, callers default it first.
func (s Strategy) Valid() bool {
	switch s {
	case StrategyPriority, StrategyFillFirst, StrategyRoundRobin, StrategyRandom, StrategyP2C, StrategyLeastUsed:
		return true
	}
	return false
}

// ValidForAlias reports whether s may be set on an alias.
func (s Strategy) ValidForAlias() bool {
	return s.Valid() || s == StrategyCost
}

// Spreads reports a strategy that spreads first tries over the live members.
func (s Strategy) Spreads() bool {
	switch s {
	case StrategyRoundRobin, StrategyRandom, StrategyP2C, StrategyLeastUsed:
		return true
	}
	return false
}

// MemberRules reports whether the strategy uses per-member rules selected by FirstHeader.
func (s Strategy) MemberRules() bool {
	return s.Spreads() || s == StrategyCost
}

// FirstHeader names the member a spreading alias's request tries first; set only by the proxy.
const FirstHeader = "X-Remora-First"

// Chain is the live chain of one alias with member rules as the reconciler last pushed it: distinct member refs
// "<provider>/<model>" (user-facing), in ranked/declared order, each with its own rule.
type Chain struct {
	Strategy Strategy
	Members  []string
	Prices   []int64 // per member, effective micro-USD per 1 M tokens, -1 = unpriced; set only for cost
}

// CostMix holds token-type shares for pricing a cost alias; shares are normalized on use.
type CostMix struct {
	In    float64 `json:"in" yaml:"in"`
	Out   float64 `json:"out" yaml:"out"`
	Cache float64 `json:"cache" yaml:"cache"`
}

// Valid reports whether all shares are finite, non-negative, and sum to more than 0.
func (m CostMix) Valid() bool {
	for _, v := range []float64{m.In, m.Out, m.Cache} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}
	}
	sum := m.In + m.Out + m.Cache
	return !math.IsInf(sum, 0) && sum > 0
}

// Member is one entry of an alias: an alias name, or "<provider>/<model>".
type Member struct{ Ref string }

// Alias is a named, ordered list of members that clients call as a model.
type Alias struct {
	Name          string
	Kind          Kind
	Members       []Member
	Capabilities  []string // advertised supported_parameters, e.g. "structured_outputs", "tools"
	ContextWindow int      // 0 = unset
	Strategy      Strategy // how the alias's own compiled chain is used; a nested alias is flattened in order
	CostMix       *CostMix // nil = learned from traffic; allowed only for StrategyCost
	// AttemptTimeoutSeconds is how long a member other than the last has for its first output (a stream's first token,
	// or the whole answer) before the next one runs; 0 = no limit. A nested alias's own value is not used.
	AttemptTimeoutSeconds int
}

// MaxAttemptTimeoutSeconds is the longest per-attempt deadline the front door takes.
const MaxAttemptTimeoutSeconds = 300

// CheckAttemptTimeout validates an alias's attempt timeout. Speech jobs run for many minutes, so they take none.
func CheckAttemptTimeout(kind Kind, seconds int) error {
	switch {
	case seconds < 0 || seconds > MaxAttemptTimeoutSeconds:
		return fmt.Errorf("attempt_timeout_seconds must be between 0 and %d", MaxAttemptTimeoutSeconds)
	case seconds > 0 && kind == KindTranscription:
		return errors.New("attempt_timeout_seconds does not apply to a transcription alias")
	}
	return nil
}

// AnyModel matches every model of a provider, used for provider-wide cooling.
const AnyModel = "*"

// Target is a provider model an alias resolves to.
type Target struct{ Provider, Model string }
