package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/47vigen/remora/internal/alias"
	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/engine/bifrost"
	"github.com/47vigen/remora/internal/proxy"
	"github.com/47vigen/remora/internal/reconcile"
	"github.com/47vigen/remora/internal/stats"
	"github.com/47vigen/remora/internal/store"
)

// LogSource reads the front door's request log; *bifrost.Client satisfies it.
type LogSource interface {
	SearchLogs(ctx context.Context, f bifrost.LogFilter) (bifrost.LogPage, error)
	GetLog(ctx context.Context, id string) (bifrost.Log, error)
	LogStats(ctx context.Context, f bifrost.LogFilter) (bifrost.LogStats, error)
	Histogram(ctx context.Context, f bifrost.LogFilter) ([]bifrost.HistogramBucket, error)
	TokenHistogram(ctx context.Context, f bifrost.LogFilter) ([]bifrost.TokenBucket, error)
	CostHistogram(ctx context.Context, f bifrost.LogFilter) ([]bifrost.CostBucket, error)
	ModelUsage(ctx context.Context, f bifrost.LogFilter) ([]bifrost.ModelUsage, error)
	LogModels(ctx context.Context, query string) ([]string, error)
}

var _ LogSource = (*bifrost.Client)(nil)

// scrubRules rewrite engine names, engine keys and loopback addresses out of text the engines wrote, in order.
var scrubRules = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?i)sk-bf-[A-Za-z0-9_-]+`), "[redacted]"},
	{regexp.MustCompile(`(?i)remora-oauth-key`), "[redacted]"},
	// The OAuth engine's front-door provider prefixes its models ("remora-oauth/codex/gpt-x") and names its routing
	// rules ("remora-oauth-codex"); users know these as "codex/gpt-x" and "codex".
	{regexp.MustCompile(`(?i)remora-oauth[/-]`), ""},
	{regexp.MustCompile(`(?i)remora-oauth`), "oauth engine"},
	{regexp.MustCompile(bifrost.SonioxProvider), bifrost.SonioxPublicName},
	{regexp.MustCompile(`(?i)cli ?proxy ?api|cliproxy`), "oauth engine"},
	{regexp.MustCompile(`(?i)bifrost`), "gateway"},
	{regexp.MustCompile(`(?i)(?:127\.0\.0\.1|localhost):[0-9]+`), "upstream"},
}

// Scrub removes engine names, engine key values and loopback addresses from s, case-insensitively. Other text,
// including non-ASCII text, is left byte for byte.
func Scrub(s string) string {
	for _, r := range scrubRules {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	return s
}

// userTarget maps a front-door provider and model to the names a user sees.
func userTarget(engineProvider, engineModel string) alias.Target {
	return reconcile.FromEngineTarget(engineProvider, engineModel)
}

// errorMessage reads error_details.error.message.
func errorMessage(details json.RawMessage) string {
	if len(details) == 0 {
		return ""
	}
	var d struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(details, &d) != nil {
		return ""
	}
	return d.Error.Message
}

// ruleAlias names the alias a routing rule belongs to, or "".
func (s *Server) ruleAlias(ctx context.Context, rule *string) string {
	if rule == nil || *rule == "" {
		return ""
	}
	name, _ := s.d.Names.AliasByRule(ctx, *rule)
	return name
}

// providerKeyNames returns a map of provider key ID to key name.
func (s *Server) providerKeyNames(ctx context.Context) map[string]string {
	if s.d.Providers == nil {
		return nil
	}
	ps, err := s.d.Providers.List(ctx)
	if err != nil {
		return nil
	}
	names := map[string]string{}
	for _, p := range ps {
		for _, k := range p.Keys {
			if k.ID != "" {
				names[k.ID] = k.Name
			}
		}
	}
	return names
}

func resolveProviderKey(names map[string]string, id string) string {
	if name := names[id]; name != "" {
		return name
	}
	return id
}

// toEntry maps a front-door log row to remora's names without provider-key resolution or attempt trails.
func (s *Server) toEntry(ctx context.Context, l bifrost.Log, rootAlias string, costs map[string]store.RequestCost) gen.LogEntry {
	return s.toEntryWithKeys(ctx, l, rootAlias, costs, nil, false)
}

// toEntryWithKeys maps a front-door log row to remora's names: the client key by its virtual key, the alias by its routing
// rule (rootAlias, the alias of the request's first attempt, when the row has none), the provider and model as the
// user knows them, the provider key name from keyNames, the cost from costs or inline Pricer (nil for processing rows),
// and the error text scrubbed of engine names.
func (s *Server) toEntryWithKeys(ctx context.Context, l bifrost.Log, rootAlias string, costs map[string]store.RequestCost, keyNames map[string]string, includeAttempts bool) gen.LogEntry {
	t := s.d.Names.Target(ctx, l.Provider, l.Model)
	e := gen.LogEntry{
		Id: l.ID, Attempt: l.FallbackIndex, Time: l.Timestamp, Provider: t.Provider, Model: t.Model,
		Status: gen.LogEntryStatus(l.Status), Stream: l.Stream,
	}
	if l.SelectedKeyID != "" {
		pk := resolveProviderKey(keyNames, l.SelectedKeyID)
		e.ProviderKey = &pk
	}
	if includeAttempts && len(l.AttemptTrail) > 0 {
		attempts := make([]gen.LogAttempt, 0, len(l.AttemptTrail))
		for _, a := range l.AttemptTrail {
			la := gen.LogAttempt{ProviderKey: resolveProviderKey(keyNames, a.KeyID)}
			if a.StatusCode != nil {
				sc := *a.StatusCode
				la.StatusCode = &sc
			}
			if a.FailureClass != "" {
				fc := a.FailureClass
				la.Failure = &fc
			}
			attempts = append(attempts, la)
		}
		e.Attempts = &attempts
	}
	if l.Status == "success" || l.Status == "error" || l.Status == "cancelled" {
		rc, ok := costs[l.ID]
		if !ok && s.d.Pricer != nil {
			rc = s.d.Pricer.Price(l)
			ok = true
		}
		if ok {
			if rc.ActualUSD != nil {
				v := finite(*rc.ActualUSD)
				e.ActualCostUsd = &v
				e.CostUsd = &v
			}
			if rc.EquivalentUSD != nil {
				v := finite(*rc.EquivalentUSD)
				e.EquivalentCostUsd = &v
			}
			if rc.ActualUSD != nil && rc.EquivalentUSD != nil {
				v := finite(rc.Saving())
				e.SavingUsd = &v
			}
			if rc.ActualState != "" {
				st := gen.CostState(rc.ActualState)
				e.ActualState = &st
			}
			if rc.EquivalentState != "" {
				st := gen.CostState(rc.EquivalentState)
				e.EquivalentState = &st
			}
		}
	}
	if l.ParentRequestID != nil && *l.ParentRequestID != "" {
		e.ParentId = new(*l.ParentRequestID)
	}
	if l.VirtualKeyID != nil && *l.VirtualKeyID != "" {
		if id, name, ok := s.d.Names.KeyByVK(ctx, *l.VirtualKeyID); ok {
			e.Key, e.KeyName = &id, &name
		}
	}
	if a := s.ruleAlias(ctx, l.RoutingRuleID); a != "" {
		e.Alias = &a
	} else if l.RoutingRuleID == nil && rootAlias != "" {
		e.Alias = new(rootAlias)
	}
	if l.Latency != nil {
		e.LatencyMs = new(int(math.Round(*l.Latency)))
	}
	if u := l.TokenUsage; u != nil {
		e.Tokens = gen.TokenUsage{Prompt: int(u.PromptTokens), Completion: int(u.CompletionTokens), Total: int(u.TotalTokens)}
	}
	if code, _ := l.Failure(); code != 0 {
		e.StatusCode = &code
	}
	if msg := errorMessage(l.ErrorDetails); msg != "" {
		text := proxy.TranslateModelError(msg, t.Provider+"/"+t.Model)
		if s.d.Redact != nil {
			text = s.d.Redact(text)
		}
		e.Error = new(Scrub(text))
	}
	return e
}

// errNoMatch is a filter naming a key or alias the front door does not know: the answer is empty, not an error.
var errNoMatch = errors.New("no log entry can match the filter")

// scope narrows f to a client key, an alias, a provider and a served model ("<provider>/<model>"), translated to
// the front door's ids. Empty arguments leave f as it is. A key or alias with no front-door id is errNoMatch.
func (s *Server) scope(ctx context.Context, f *bifrost.LogFilter, key, aliasName, provider, model string) error {
	if key != "" {
		vk, ok := s.d.Names.VKByKey(ctx, key)
		if !ok {
			return errNoMatch
		}
		f.VirtualKeyIDs = []string{vk}
	}
	if aliasName != "" {
		rule, ok := s.d.Names.RuleByAlias(ctx, aliasName)
		if !ok {
			return errNoMatch
		}
		f.RoutingRuleIDs = []string{rule}
	}
	if provider != "" || model != "" {
		f.Providers, f.Models = s.d.Names.EngineFilter(ctx, provider, model)
	}
	if provider != "" && model == "" && isSubscription(provider) {
		status := ""
		if len(f.Status) == 1 {
			status = f.Status[0]
		}
		ms, err := s.subscriptionModels(ctx, provider, f.Start, f.End, status)
		if err != nil {
			return err
		}
		if len(ms) == 0 {
			return errNoMatch
		}
		f.Models = ms
	}
	return nil
}

// subscriptionModelsTTL bounds how long subscriptionModels caches LogModels results per provider.
const (
	subscriptionModelsTTL  = 60 * time.Second
	subscriptionProbeLimit = 200
	maxRollupGap           = 2 * time.Minute
)

type subModelsEntry struct {
	models []string
	at     time.Time
}

// subscriptionModels lists the models a subscription provider has served. The front door logs every subscription
// provider under the OAuth engine's one provider, so the provider alone would match them all; its models, which
// carry its name as their prefix, tell them apart.
//
// When the local stats rollup reports complete coverage of [start, end], combine the rollup's models with any
// in-flight processing rows and the short unpolled tail seam (avoiding the front door's 30-day LogModels scan).
// Otherwise (partial restart backfill, dropped feed, out-of-coverage range, or probe overflow), fall back to
// cached LogModels (60s TTL; errors never cached).
func (s *Server) subscriptionModels(ctx context.Context, provider string, start, end *time.Time, status string) ([]string, error) {
	prefix := provider + "/"
	if ms, ok, err := s.subscriptionModelsFromRollup(ctx, provider, prefix, start, end, status); err != nil {
		return nil, err
	} else if ok {
		return ms, nil
	}
	now := s.now()
	if v, ok := s.subModelsCache.Load(provider); ok {
		e := v.(subModelsEntry)
		if age := now.Sub(e.at); age >= 0 && age < subscriptionModelsTTL {
			return slices.Clone(e.models), nil
		}
	}
	all, err := s.d.Logs.LogModels(ctx, prefix)
	if err != nil {
		return nil, err
	}
	ms := slices.DeleteFunc(slices.Clone(all), func(m string) bool { return !strings.HasPrefix(m, prefix) })
	s.subModelsCache.Store(provider, subModelsEntry{models: slices.Clone(ms), at: s.now()})
	return ms, nil
}

func (s *Server) subscriptionModelsFromRollup(ctx context.Context, provider, prefix string, start, end *time.Time, status string) ([]string, bool, error) {
	if s.d.Stats == nil || start == nil || end == nil {
		return nil, false, nil
	}
	coveredFrom, coveredTo, active, ok := s.d.Stats.Coverage()
	if !ok || start.Before(coveredFrom) || (end.After(coveredTo) && end.Sub(coveredTo) > maxRollupGap) {
		return nil, false, nil
	}
	pairs, err := s.d.Stats.ModelPairs(ctx, *start, *end, func(d stats.Dimensions) bool {
		return d.Provider == bifrost.OAuthProvider && strings.HasPrefix(d.Model, prefix)
	})
	if err != nil {
		return nil, false, nil
	}
	seen := make(map[string]struct{}, len(pairs))
	for _, p := range pairs {
		seen[p.Model] = struct{}{}
	}
	for _, m := range active {
		if strings.HasPrefix(m, prefix) {
			seen[m] = struct{}{}
		}
	}
	probe := func(f bifrost.LogFilter) (bool, error) {
		page, err := s.d.Logs.SearchLogs(ctx, f)
		if err != nil {
			return false, err
		}
		if page.Total > int64(len(page.Logs)) {
			return false, nil
		}
		for _, l := range page.Logs {
			if l.Provider == bifrost.OAuthProvider && strings.HasPrefix(l.Model, prefix) {
				seen[l.Model] = struct{}{}
			}
		}
		return true, nil
	}
	providers := []string{bifrost.OAuthProvider, provider}
	if status == "" || status == "processing" {
		complete, err := probe(bifrost.LogFilter{
			Providers: providers,
			Status:    []string{"processing"},
			Start:     start,
			End:       end,
			Limit:     subscriptionProbeLimit,
			NoContent: true,
		})
		if err != nil || !complete {
			return nil, false, err
		}
	}
	if end.After(coveredTo) && status != "processing" {
		gapStart := coveredTo.Add(-time.Second)
		if gapStart.Before(*start) {
			gapStart = *start
		}
		statuses := []string{"success", "error", "cancelled"}
		if status != "" {
			statuses = []string{status}
		}
		complete, err := probe(bifrost.LogFilter{
			Providers: providers,
			Status:    statuses,
			Start:     &gapStart,
			End:       end,
			Limit:     subscriptionProbeLimit,
			NoContent: true,
		})
		if err != nil || !complete {
			return nil, false, err
		}
	}
	ms := make([]string, 0, len(seen))
	for m := range seen {
		ms = append(ms, m)
	}
	slices.Sort(ms)
	return ms, true, nil
}

// statsWindow is the default time range: the 24 hours before to.
const statsWindow = 24 * time.Hour

// timeRange resolves the contract's from and to: to defaults to now, from to 24 hours before to.
func (s *Server) timeRange(from, to *time.Time) (time.Time, time.Time, error) {
	end := s.now()
	if to != nil {
		end = *to
	}
	start := end.Add(-statsWindow)
	if from != nil {
		start = *from
	}
	if start.After(end) {
		return time.Time{}, time.Time{}, badRequest("from must not be after to")
	}
	return start, end, nil
}

// toFilter maps listLogs' parameters to a front-door filter: remora names become engine ids, the time range takes
// the contract's defaults, q searches the content. A key or alias the front door does not know is errNoMatch.
func (s *Server) toFilter(ctx context.Context, p gen.ListLogsParams) (bifrost.LogFilter, error) {
	var f bifrost.LogFilter
	start, end, err := s.timeRange(p.From, p.To)
	if err != nil {
		return f, err
	}
	f.Start, f.End = &start, &end
	if p.Status != nil {
		f.Status = []string{string(*p.Status)}
	}
	if err := s.scope(ctx, &f, deref(p.Key), deref(p.Alias), deref(p.Provider), deref(p.Model)); err != nil {
		return f, err
	}
	if p.Status == nil && p.Provider != nil && isSubscription(*p.Provider) {
		// Error rows in the front door carry an empty selected_key_id, so filtering by key ID drops failures.
		// Without sqlite_stat1, a single-element provider IN (?) makes SQLite pick the unbounded single-column
		// idx_logs_provider over timestamp bounds. Passing a two-element provider IN (?, ?) alongside all four
		// statuses steers SQLite onto the composite idx_logs_status_timestamp index with zero lost rows; the
		// upstream engine fix is a composite (provider, timestamp) index.
		f.Status = []string{"success", "error", "processing", "cancelled"}
		if slices.Equal(f.Providers, []string{bifrost.OAuthProvider}) {
			f.Providers = []string{bifrost.OAuthProvider, *p.Provider}
		}
	}
	f.ContentSearch = deref(p.Q)
	return f, nil
}
