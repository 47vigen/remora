# Cost Strategy Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A seventh alias strategy, `cost`. Each request on a `cost` alias goes to the member that is cheapest right
now on the Surplus market, priced with the alias's own token mix. A conversation stays on its member until another
member is at least 20 % cheaper. With no prices, the alias behaves as `priority`.

**Architecture:** No engine change. The ranking runs off the request path, in the reconciler. A new `costroute.Ranker`
orders a `cost` alias's live members. Priced Surplus members come first, cheapest first. Unpriced and non-Surplus
members follow in declared order. The reconciler compiles this order into the header-selected rules from plan 12: a
default rule, plus one rule per live member whose fallbacks are the rest of the cost order. It then publishes the
ordered chain with each member's effective price to the `proxy.Picker`. Each market refresh and each hourly mix refresh
calls `Reconciler.Sync`, so a new order reaches the rules and the Picker. Per request, `Picker.Pick` does one map lookup
on the existing affinity key and one comparison. It returns either the sticky member or the cheapest one.

**Tech Stack:** Go 1.27, `sync`, `sync/atomic`, SQLite migrations, oapi-codegen, Bun + Vite + HeroUI v3 (`web/`), the
MCP server (`internal/mcp`), Docker Compose e2e with the fakes image, `tools/bench`.

**Spec:** `docs/specs/2026-12-03-cost-surplus-keys-design.md`, §3 "The `cost` strategy", the "Reversed from the
2026-10-16 spec" section, Shared contracts (release 3, `0016_cost_strategy.sql`, `cost_mix`), and the Verification
rule. It extends plan 12 (`docs/plans/2026-10-16-12-routing-strategies.md`, Tasks 2–3): `X-Remora-First`, the
`Picker` and per-member rules.

## Global Constraints

- **Branch `cost-strategy`.** Cut it from `main` after release 2 (`docs/plans/2026-12-03-15-surplus-provider.md`) has
  merged. Open one PR to `main`.
- **`engines/` is not touched.** This release has no engine change and no `docs/patches.md` row.
- **`cost` is alias-only.** `alias.Strategy.Valid()` keeps the six names, because accounts use it (and so does
  release 4 for keys). Only alias sites accept `cost`, through `ValidForAlias()`. The OpenAPI `RoutingStrategy` enum
  and the `account_strategies` schema keep exactly six names.
- **Fakes only.** No test, gate or bench calls a real upstream. No production store, dump or backup is copied, read
  or restored. The one real Surplus smoke call that the spec's Verification rule asks for is a manual step that the
  owner approves (Task 9 Step 4). It sits outside every test and gate.
- **Light gates sized to the diff.** Every task runs `go test -race` on the packages it touches and
  `golangci-lint run`. A task that touches `api/openapi.yaml` or `web/` also runs
  `cd web && bun run gen && bun run typecheck && bun run lint && bun run test`. The full `make lint test` and the
  focused e2e run once, in Task 9.
- **No allocation-heavy work per request.** Ranking, the token mix and price lookups never run on the request path.
  `Pick` on a sticky hit makes 0 allocations.
- **Unpriced is never `0`.** An unpriced member has a `null` or absent price in Go views, the API, MCP and the UI.
- **No owner infrastructure, host names, keys or product names** in code, fixtures or docs. Surplus is the spec's
  public provider kind, so its name may appear. No engine name in a user-facing string. Files are in English.
- **Conventional Commits with scopes.** Commit bodies say why and cite the lines they rely on.

## Review Focus

1. **An account or key strategy of `cost`.** It must be refused on every path: API, file and service. Tests:
   `TestSetAccountStrategyRefusesCost` and `TestValidateAccountStrategiesRefusesCost` (Task 1).
2. **Member-rule traffic counts toward the learned mix.** Without this, a `cost` alias reads as zero history and
   stays on 3:1:0 forever. Tests: `TestPublishRuleAliasesIncludesMemberRules` (Task 3) and
   `TestRankerMixCountsMemberRules` (Task 2).
3. **The 20 % boundary and session binding.** A member exactly 20 % cheaper triggers the switch; 19.9 % does not.
   A session binds to the member that was picked, not to the one that served after a fallback. An unpriced sticky
   member gives way to any priced one. Tests: `TestPickCostMargin`, `TestPickCostBindsToPick` and
   `TestPickCostUnpricedSticky` (Task 4).
4. **A bounded session map.** When the map is full, no new session is recorded and the request gets the cheapest
   member. Idle entries expire after 1 h. Test: `TestPickCostMapBounded` (Task 4).
5. **Every member dropped** (all with zero healthy sellers): the whole chain is kept in declared order, as `Filter`
   does (`internal/reconcile/reconcile.go:77-79`). Test: `TestOrderAllDroppedKeepsDeclared` (Task 2).

## Code facts this plan relies on

- `Picker.Pick` switches on `c.Strategy` (`internal/proxy/pick.go:58-95`). `SetChains` keeps cursors per alias
  (`:34-54`). `Started` counts served-by (`:100-105`). `loadKey` drops a thinking suffix (`:110-115`).
- The strategy names are at `internal/alias/alias.go:20-48`. `Chain` is at `:53-58` and `Alias` at `:64-71`.
- The call site is `internal/proxy/proxy.go:334-336`: `info.first = p.Picker.Pick(model)`, with `info` built at
  `:278` (headers, raw body, `bodySpans`). `rewrite` sets `X-Remora-First` (`:433-435`) and computes `affinityKey`
  for every request (`:437`). `Started` is called in `modifyResponse` (`:492-494`). Only `forward` builds a `reqInfo`.
- `affinityKey(h, vk, promptCacheKey, firstUser)` (`internal/proxy/session.go:86-102`): the client's `X-Session-ID`,
  `X-Opencode-Session` or `prompt_cache_key`, otherwise a hash of the client key and the first user message, otherwise
  `""`. The parts come from `scanBody` spans (`:105-113`, `scan.go:86`), with no reparse.
- `aliasRules` (`internal/reconcile/desired.go:287-351`) runs `Filter` (cooling and unavailable accounts) after
  validation (`:310-317`), de-duplicates spreading chains (`:319-327`), returns one rule when not spreading or with
  fewer than 2 routes (`:338-340`), and otherwise builds a default rule (`DefaultRuleCEL`, `:40-46`) plus member rules
  with rotated fallbacks (`:343-350`). The chains are collected at `desired.go:224`.
- `Reconciler.Filter`, `Publish` and `Sync` are at `internal/reconcile/reconcile.go:77-85,116`. `Publish` runs only
  after a committed pass (`:192-195`). `pushRules` holds name → id for every pushed rule in `kept`, but stores the id
  only for `dr.Alias != ""` (`:611-680`, `:678-679`). `engine_sync` has only `object, mac`
  (`internal/store/migrations/0002_inference_core.sql:45-48`).
- `serve.go`: the cooler calls `rec.Sync` on a change (`cmd/remora/serve.go:174-177`), and `rec.Filter` is set at
  `:184-187`. The Picker is wired at `:190-191` and `:285`.
- Stats by alias match one rule id (`internal/api/stats.go:153`, `RuleByAlias`; `internal/store/aliases.go:22`), so
  member-rule rows are not attributed to their alias today. The rollup has no cache-read column
  (`internal/stats/rollup.go:20-40`). Release 1 adds one.
- Strategy validation and copy: `internal/config/file.go:178-189`, `internal/api/aliases.go:65-76`,
  `internal/accounts/strategy.go:75`, `internal/api/accounts.go:263`,
  `internal/importer/omniroute/convert.go:195-200`. Enums: `api/openapi.yaml:1714-1723`,
  `api/remora.schema.json:28,89-90` and `internal/config/remora.schema.json` (byte-identical copies). UI:
  `web/src/routes/_app/aliases/-lib/alias-form.ts`, `web/src/lib/routing.tsx:13` (icon map),
  `web/src/routes/_app/aliases/$name.tsx:232,309-319`, `-components/ChainPreview.tsx`.
- The alias store columns are at `internal/store/aliases.go:38,87-92`.
- `AliasChain` and `ChainTarget` are at `api/openapi.yaml:1735-1753`. They serve `GET /api/aliases/{name}/chain`
  (`internal/api/aliases.go:210-223`) and `POST /api/aliases/compile` (`:226-243`). MCP `remora_inspect` aliases reads
  the chain (`internal/mcp/read.go:183-191`), and `remora_alias_compile` calls compile (`:96-102`). Extending
  `AliasChain` therefore covers the console and both MCP tools.

## Interfaces consumed (releases 1 and 2; assumed signatures — adapt names, not behaviour)

```go
// internal/stats (release 1): token sums of terminal attempts over the rollup, grouped by front-door rule id.
// Input excludes cache reads (if release 1's input includes them, TokenMix's caller subtracts CacheRead).
type TokenMix struct{ Requests, Input, Output, CacheRead int64 }
func (s *Store) TokensByRule(ctx context.Context, since time.Time) (map[string]TokenMix, error)
// If release 1 shipped only a per-alias query keyed by RuleByAlias, Task 2 adds TokensByRule beside it (one
// GROUP BY rule_id over the same minute table) — the per-alias form misses member rules (Review Focus 2).

// internal/surplus (release 2): the in-memory market snapshot.
type Quote struct {
    Input, Output, CacheRead, CacheWrite int64 // best trusted price, micro-USD per 1 M tokens; 0 = not quoted
    HealthySellers int
    Discount       float64 // percent off the direct price
    Trend          string  // as release 2 names it, e.g. "up" | "down" | "flat"
}
func (m *Market) Quote(provider, model string) (Quote, bool) // false: not a Surplus provider/model, or no snapshot of it
func (m *Market) Ready() bool                                // at least one snapshot loaded
func (m *Market) OnUpdate(fn func())                         // after each successful refresh
// e2e: the fake Surplus in test/fakes (markets, models, balance), and the test-only base-URL override release 2
// defines (assumed REMORA_SURPLUS_BASE_URL). The market is read once at boot; e2e never waits for a refresh.
```

## Interfaces produced

```go
// internal/alias
const StrategyCost Strategy = "cost"
var AliasStrategies = append(slices.Clone(Strategies), StrategyCost) // UI and docs order
func (s Strategy) ValidForAlias() bool  // Valid() || s == StrategyCost
func (s Strategy) MemberRules() bool    // Spreads() || s == StrategyCost: header-selected member rules
type CostMix struct{ In, Out, Cache float64 } // JSON {in, out, cache}; shares, normalized on use
// Alias gains CostMix *CostMix (nil = learned). Chain gains Prices []int64: per member, effective micro-USD per
// 1 M tokens, -1 = unpriced; set only for cost.

// internal/costroute
type Market interface {
    Quote(provider, model string) (surplus.Quote, bool)
    Ready() bool
}
type Ranker struct{ /* market, tokens func, atomic mix map, atomic rule→alias map, now */ }
func New(m Market, tokens func(ctx context.Context, since time.Time) (map[string]stats.TokenMix, error), now func() time.Time) *Ranker
func (r *Ranker) SetRuleAliases(ids map[string]string) // rule id → alias; Reconciler.RuleAliases
func (r *Ranker) RefreshMix(ctx context.Context) error // 7 days, every rule of each alias
func (r *Ranker) Run(ctx context.Context, sync func(context.Context) error) // hourly RefreshMix, then sync
func (r *Ranker) Order(a alias.Alias, refs []string) (ordered []string, prices []int64) // Reconciler.Rank
func (r *Ranker) Explain(a alias.Alias, refs []string, cooling map[alias.Target]time.Time) View
type MemberView struct {
    Ref            string
    State          string   // "priced" | "unpriced" | "cooling" | "no-sellers"
    EffectiveUSD   *float64 // USD per 1 M tokens at the mix; nil unless priced
    DiscountPct    *float64
    Trend          *string
    HealthySellers *int
}
type View struct {
    Mix       alias.CostMix
    MixSource string // "pinned" | "learned" | "default"
    Members   []MemberView // in ranked order, then dropped members
    Pick      string       // the member a new session gets now; "" when the chain is empty
    Reason    string       // one plain sentence
}

// internal/reconcile: Reconciler gains
Rank        func(a alias.Alias, refs []string) (ordered []string, prices []int64) // nil = declared order
RuleAliases func(ids map[string]string) // after a committed pass: every alias rule id (default and #n) → alias

// internal/proxy
func (p *Picker) Pick(aliasName, session string) string // session = affinityKey, "" = no stickiness
const (
    costSessionTTL  = time.Hour
    costSessionCap  = 65536 // *my call*: about 25 MB at worst with 256-byte keys
    costSwitchRatio = 0.8   // another member at ≤ 80 % of the sticky member's price takes the session
)
```

---

## Before Task 1: baseline

- [ ] On the branch's base commit, run
  `go test -run '^$' -bench 'RequestPath|PickP2C' -benchmem -count 5 ./internal/proxy/ | tee /tmp/bench-base.txt`
  and `make image fakes-image && make bench`. Keep `bench-results/*.txt` (it is gitignored) and note the `chat c=10`
  p99 as `b1`. Task 9 compares against these numbers.

---

### Task 1: The `cost` name, `cost_mix`, migration, and the edges that accept them

**Files:**
- Create: `internal/store/migrations/0016_cost_strategy.sql`
- Modify: `internal/alias/alias.go`, `internal/store/aliases.go` (`:38`, `:87-92`), `internal/api/aliases.go`
  (`fromGenAlias`, `toGenAlias`, `badStrategy`), `api/openapi.yaml`, `internal/config/{file,plan,export}.go`, both
  `remora.schema.json` copies (same bytes), `internal/importer/omniroute/convert.go:197`. Regenerate
  `internal/api/gen` (`go generate ./internal/api/gen`) and `web/src/client` (`cd web && bun run gen`).
- Test: `internal/alias/alias_test.go`, `internal/store/store_test.go`, `internal/store/aliases_test.go`,
  `internal/api/{aliases,accounts}_test.go`, `internal/config/{file,service}_test.go`,
  `internal/importer/omniroute/convert_test.go`

Migration `0016_cost_strategy.sql`:

```sql
-- A cost alias may pin its token mix as JSON {"in":…,"out":…,"cache":…}; NULL = learned from its own traffic.
-- strategy is free TEXT (0006), so "cost" needs no change there.
ALTER TABLE aliases ADD COLUMN cost_mix TEXT CHECK (cost_mix IS NULL OR json_valid(cost_mix));
```

OpenAPI changes:
- A new schema `AliasStrategy`: the six names plus `cost`, one description line each. The `cost` line reads "the
  cheapest live member on the Surplus market at the alias's token mix; a conversation stays on its member unless
  another is at least 20 % cheaper; with no prices, the same as priority."
- `Alias.strategy` changes to `$ref: AliasStrategy`. `RoutingStrategy` is unchanged.
- `Alias.cost_mix` is an optional `CostMix {in, out, cache}`: each a number ≥ 0, with `in + out + cache > 0`.

Validation copy:
- API: `strategy must be one of priority, fill-first, round-robin, random, p2c, least-used, cost; got "<v>"`.
- File: `<path>.strategy: "<v>" is not one of priority, fill-first, round-robin, random, p2c, least-used, cost`.
- `cost_mix` on a non-`cost` alias, in both API and file: `cost_mix applies only to strategy cost` (*my call*: no
  silent dead setting).
- A negative value, a non-finite value or a zero sum: `cost_mix: shares must be ≥ 0 and add up to more than 0`.

The account sites (`accounts/strategy.go:75`, `api/accounts.go:263`, `file.go:187`) keep `Valid()`.

`Plan` compares `cost_mix` and reports it as an update field. `Export` writes it only when it is set. The importer
keeps calling `ValidForAlias`: OmniRoute has no `cost`, and a stored `cost` would degrade to `priority` without
prices.

- [ ] **Step 1: Write the failing tests.**

```go
func TestStrategyNames(t *testing.T) // extend: Valid("cost") false; ValidForAlias("cost") true, six true, "" false;
// MemberRules: the four spreading + cost; AliasStrategies ends with cost
func TestMigrationAddsCostMix(t *testing.T) // db at 0015 → Open → column exists; '{"in":1}' accepted, 'x' refused
// TestOpenAppliesMigrations expects the new file count
func TestPutAliasCostMixRoundTrip(t *testing.T) // {cost, {0.7,0.1,0.2}} read back equal; nil read back nil
func TestFromGenAliasCost(t *testing.T)   // "cost" ok; cost_mix with "random" → 400 copy; {0,0,0} → 400; {-1,1,0} → 400
func TestSetAccountStrategyRefusesCost(t *testing.T) // PUT /api/accounts/strategies/codex {"strategy":"cost"} → 400
func TestValidateCostAlias(t *testing.T)  // file: cost ok; cost_mix on priority → error at aliases[0].cost_mix
func TestValidateAccountStrategiesRefusesCost(t *testing.T) // account_strategies: {codex: cost} → error
func TestPlanCostMix(t *testing.T)        // stored nil vs file {in:1} → update ["cost_mix"]; equal → none
func TestExportCostMix(t *testing.T)      // set → written; nil → omitted
// convert_test.go table: "cost" → kept as written, no warning
```

- [ ] **Step 2: Run** `go test -race ./internal/alias/ ./internal/store/ ./internal/api/ ./internal/config/ ./internal/importer/...`.
  Expected: FAIL (`undefined: alias.StrategyCost`, migration count).
- [ ] **Step 3: Implement** as specified. In `desired.go` replace the two `st.Spreads()` checks (`:319`, `:338`) with
  `st.MemberRules()` for now. Until Task 3, a `cost` alias compiles like `priority` order with member rules.
- [ ] **Step 4: Run** the Step 2 command, then
  `cd web && bun run gen && bun run typecheck && bun run lint && bun run test`. Expected: PASS. If typecheck fails
  because a `Record<RoutingStrategy, …>` map (such as `web/src/lib/routing.tsx:13`) now meets `AliasStrategy`, add a
  `cost` entry with an icon from the existing icon set. The full UI work is in Task 7.
- [ ] **Step 5: Commit** `feat(alias): the cost strategy name and a pinnable token mix`.

### Task 2: The ranker

**Files:**
- Create: `internal/costroute/ranker.go`, `internal/costroute/ranker_test.go`
- Modify (only if release 1 lacks it): `internal/stats/query.go` (`TokensByRule`), `internal/stats/query_test.go`

**Rules (spec §3, exactly):**
- **Mix.** A pinned `CostMix` is normalized and has source `pinned`. Otherwise the mix is the sum of `TokensByRule`
  over every rule id that `SetRuleAliases` maps to the alias, since `now − 7 × 24 h`. With `Requests ≥ 50`, the shares
  are `Input, Output, CacheRead` divided by their sum, source `learned`. With fewer requests or zero tokens, the mix is
  `{0.75, 0.25, 0}`, source `default`. The mix is held in an `atomic.Pointer[map[string]alias.CostMix]` that only
  `RefreshMix` writes.
- **Price.** For each ref, cut the thinking suffix with `alias.ParseThinking`, as `loadKey` does (`pick.go:110`), then
  call `Quote(provider, model)`:
  - Not ok, or `Input == 0 && Output == 0`: the member is unpriced.
  - `HealthySellers == 0`: the member is dropped.
  - Otherwise `effective = round(in·Input + out·Output + cache·CacheRead)`. When the cache share is above 0 and
    `CacheRead == 0`, the cache share is priced at `Input` (*my call*: never cheaper than the market says).
- **Order.** If `!Market.Ready()`, return `(refs, all -1)`, which is the declared order, `priority`. Otherwise:
  priced members by effective price ascending, with a stable sort so ties keep declared order; then unpriced members
  in declared order. Dropped members are left out. If every member is dropped, return `(refs, all -1)`.
- **Scope of drops.** Cooling and disabled members (accounts) never reach `Order`, because `Filter` removed them
  first (`desired.go:310-317`). `Explain` marks cooling members from the cooling map it is given.
- **Explain.** `Pick` is `ordered[0]`. `Reason` is one of:
  - `"Cheapest live member at this alias's token mix."`
  - `"No market prices yet: members are tried in declared order."`
  - `"No priced member is live: the first other member in declared order."`
  - `"Every Surplus member has no healthy sellers: declared order."`

  `EffectiveUSD` is `effective / 1e6`, the USD per 1 M tokens.

- [ ] **Step 1: Write the failing tests** (`fakeMarket` is a map of quotes plus a `ready` flag; the clock is fixed).

```go
func TestOrderCheapestFirst(t *testing.T)      // a 300/1200, b 100/400, c not Surplus, mix 3:1 → [b a c]; prices [175 525 -1]
func TestOrderTiesKeepDeclared(t *testing.T)   // a and b equal → [a b]
func TestOrderDropsNoSellers(t *testing.T)     // b HealthySellers 0 → [a c]; Explain marks b "no-sellers"
func TestOrderAllDroppedKeepsDeclared(t *testing.T) // every Surplus member has 0 sellers, no others → refs as given, prices -1
func TestOrderNoSnapshotIsPriority(t *testing.T)    // Ready false → refs as given, prices -1; reason "No market prices yet…"
func TestOrderThinkingSuffix(t *testing.T)     // ref "s/m:high" is priced from Quote("s","m")
func TestOrderCacheShareWithoutCachePrice(t *testing.T) // mix {0.5,0,0.5}, CacheRead 0, Input 100 → effective 100
func TestMixPinnedLearnedDefault(t *testing.T) // pinned {7,1,2} → {.7,.1,.2} "pinned"; 60 requests in:300 out:100
// cache:600 → {.3,.1,.6} "learned"; 49 requests → {.75,.25,0} "default"
func TestRankerMixCountsMemberRules(t *testing.T) // rule ids r0 (default) and r1, r2 (#1, #2) map to "x": 20+20+20
// requests → 60 ≥ 50 → learned; only r0 → default
func TestRankerMixWindow(t *testing.T)         // RefreshMix passes since == now-168h to the tokens func
func TestExplainUnpricedIsNil(t *testing.T)    // an unpriced member: EffectiveUSD, DiscountPct, HealthySellers nil
func BenchmarkOrder(b *testing.B)              // 8 members, recorded in the commit body (off the request path)
```

  If release 1 has no `TokensByRule`, also add
  `func TestTokensByRule(t *testing.T) // two rules, two minutes inside and one outside the window → sums per rule`.

- [ ] **Step 2: Run** `go test -race ./internal/costroute/ ./internal/stats/`. Expected: FAIL (`undefined: New`).
- [ ] **Step 3: Implement** as specified. `Order` reads the atomics and allocates only its two result slices.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(costroute): rank a cost alias's members by effective price at its token mix`.

### Task 3: Cost-ordered rules and rule-id attribution in the reconciler

**Files:**
- Modify: `internal/reconcile/desired.go` (`aliasRules`, `desiredRule` gains `Owner string`),
  `internal/reconcile/reconcile.go` (fields `Rank` and `RuleAliases`; `pushRules` records `Owner`; publish after commit)
- Test: `internal/reconcile/reconcile_test.go`

**Behaviour:**
- `aliasRules`, for `st == alias.StrategyCost`:
  1. De-duplicate as the spreading strategies do.
  2. Build `refs` and `routes` as today.
  3. Call `ordered, prices := r.Rank(all[name], refs)`. A nil `Rank` means `ordered = refs` and all prices `-1`.
  4. Reorder `routes` to match `ordered`.
  5. Build the default rule: target `ordered[0]`, fallbacks `ordered[1:]`, CEL `DefaultRuleCEL(name, ordered)`.
  6. Build a member rule for each `ordered[i]`: target `ordered[i]`, fallbacks = `ordered` without `i`, in cost order.
     This is the spec's "the others are its fallbacks". It is not the rotation at `:347`.
  7. Return `&alias.Chain{Strategy: cost, Members: ordered, Prices: prices}`.

  Fewer than 2 routes means one rule, as today (`:338-340`). The spreading branch is untouched.
- Member rules carry `Owner: name`, and the default rule carries `Alias: name` as today. `pushRules` adds every
  pushed rule's id with `Alias` or `Owner` to `p.ruleAliases[id] = alias`. After the same committed-pass point as
  `Publish` (`reconcile.go:192-195`), it calls `r.RuleAliases(p.ruleAliases)` when that is set. Nothing is persisted:
  every pass lists the engine's rules and fills `kept` (`:611-680`).
- Because rules follow prices, a price change that reorders members updates the rules on the next `Sync`. The front
  door receives only rules whose MAC changed (`:656-667`).

- [ ] **Step 1: Write the failing tests.**

```go
func TestSync_CostAliasRulesFollowRank(t *testing.T) // members [a b c], Rank → [c a b] prices [1 2 -1] → default
// target c fallbacks [a b]; member rule for a: target a, fallbacks [c b]; Publish chain {cost, [c a b], [1 2 -1]}
func TestSync_CostAliasNilRankIsDeclared(t *testing.T) // Rank nil → order and fallbacks as declared, prices all -1
func TestSync_CostAliasReorderUpdatesOnlyChangedRules(t *testing.T) // second Sync with a new order → rules updated;
// same order → no UpdateRoutingRule
func TestSync_CostAliasOneLiveMember(t *testing.T) // Filter keeps one → one rule, no chain published
func TestPublishRuleAliasesIncludesMemberRules(t *testing.T) // cost alias of 3 → 4 ids map to it; priority alias → 1;
// failed Change → not called
```

- [ ] **Step 2: Run** `go test -race ./internal/reconcile/`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** the same command. Expected: PASS, with plan 12's spreading tests unchanged.
- [ ] **Step 5: Commit** `feat(reconcile): compile a cost alias's rules in price order and publish every rule's alias`.
  The body explains why fallbacks follow price and not rotation, and why member-rule ids are needed for the mix
  (`internal/api/stats.go:153` matches one id).

### Task 4: Sticky cost picks in the proxy

**Files:**
- Create: `internal/proxy/costsession.go`
- Modify: `internal/proxy/pick.go`, `internal/proxy/proxy.go` (`reqInfo.affinity`, `forward`, `rewrite`),
  `internal/proxy/bench_test.go`
- Test: `internal/proxy/{pick,costsession,proxy}_test.go`

**Behaviour:**
- `Pick(aliasName, session)` adds a `case alias.StrategyCost`, with chain `c`:
  1. If `session == ""`, return `c.Members[0]`.
  2. Look up `sessKey{alias, session}`, a struct key so the lookup makes no allocation.
  3. With a sticky ref `s` at index `i` in `c.Members` (it is still live, because the chain is the live set), keep
     `s`, unless `c.Prices[0] >= 0` and either `c.Prices[i] < 0` or `c.Prices[0] <= costSwitchRatio * c.Prices[i]`.
     Then switch to `c.Members[0]`. Compare the prices as integers: `c.Prices[0]*5 <= c.Prices[i]*4`.
  4. If the sticky ref is missing from the chain (cooled, dropped or gone), switch to `c.Members[0]`.
  5. Store the pick with `at = now`.

  The session binds to the pick, not to served-by (*my call*). A fallback that served once does not move the
  conversation. Cooling moves it once the member cools.
- The other strategies ignore `session`.
- `costSessions` is a mutex-guarded `map[sessKey]costEntry{ref string; at int64}`:
  - A hit updates `at` in place.
  - A new entry is added only when `len < costSessionCap`. A full map adds nothing, so that request gets
    `Members[0]` and has no stickiness.
  - A sweep that drops entries idle for more than `costSessionTTL` runs at most once a minute. It runs inline,
    guarded by an atomic last-sweep time (shortcut: one O(n) pass per minute under the lock; move it to a ticker if
    the bench shows a p99 step).
  - `SetChains` leaves the map alone: entries for removed aliases expire within the hour.
- `forward` computes `info.affinity = affinityKey(r.Header, key.VKValue, sp.promptCacheKeyIn(raw),
  affinitySource(raw, sp))` once, before `Pick`, and passes it to `Pick(model, info.affinity)`. `rewrite` reuses
  `info.affinity` (`proxy.go:437`). The request path does the same hash work as before, once.

- [ ] **Step 1: Write the failing tests.**

```go
func TestPickCostCheapestForNewSession(t *testing.T) // chain [b a c] → b; session "" → b and nothing stored
func TestPickCostSticky(t *testing.T)        // s1 gets b; chain becomes [a b] prices [90 100] → s1 keeps b
func TestPickCostMargin(t *testing.T)        // sticky b at 100: a at 80 → switch; a at 81 → keep (exactly 20 % switches)
func TestPickCostUnpricedSticky(t *testing.T) // sticky c at -1; chain [a c] prices [50 -1] → a
func TestPickCostMemberGone(t *testing.T)    // sticky b; SetChains without b → Members[0]
func TestPickCostBindsToPick(t *testing.T)   // pick b; Started("a/x") → next Pick for the session still b
func TestPickCostIdleExpiry(t *testing.T)    // clock +61 min after last use → treated as new (cheapest)
func TestPickCostMapBounded(t *testing.T)    // cap 2 (test hook): s1, s2 stored; s3 → cheapest, len stays 2
func TestPickCostConcurrent(t *testing.T)    // 8 goroutines × 1000 picks over 100 sessions under -race
func TestAffinityComputedOnce(t *testing.T)  // forward → rewrite: X-Bf-Eh-X-Session-Affinity equals info.affinity
func BenchmarkPickCostSticky(b *testing.B)   // 4 members, sticky hit: 0 allocs/op, well under 1 µs/op
```

- [ ] **Step 2: Run** `go test -race ./internal/proxy/ -run 'PickCost|Affinity'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Update the existing `Pick(x)` callers and tests to `Pick(x, "")`.
- [ ] **Step 4: Run** `go test -race ./internal/proxy/` and
  `go test -run '^$' -bench 'RequestPath|PickP2C|PickCostSticky' -benchmem -count 5 ./internal/proxy/ | tee /tmp/bench-cost.txt`.
  Expected: PASS. `PickCostSticky` makes 0 allocs/op. `RequestPath` allocs/op are not above the baseline, and its ns/op
  is within noise of `/tmp/bench-base.txt` (compare with `benchstat` when it is installed).
- [ ] **Step 5: Commit** `feat(proxy): keep a conversation on its cost member unless another is 20 % cheaper`. The
  body records both benchmarks.

### Task 5: Wiring in `serve`

**Files:**
- Modify: `cmd/remora/serve.go`
- Test: `cmd/remora/serve_test.go` (or the existing wiring test of the package)

**Wiring:**
- After the market from release 2 and the stats store exist, create
  `ranker := costroute.New(market, statsStore.TokensByRule, nil)` and set `rec.Rank = ranker.Order` and
  `rec.RuleAliases = ranker.SetRuleAliases`, both before the first `rec.SyncAll` (`:192`).
- After the first `SyncAll`, call `ranker.RefreshMix(ctx)` and log a failure, which is not fatal: the default mix
  applies. Then call `rec.Sync`.
- `market.OnUpdate(func(){ _ = rec.Sync(rctx) })`. A failure is retried by the reconciler's timer.
- `loops.Go(func(){ ranker.Run(rctx, rec.Sync) })` beside the other loops.
- The API dependency gets the ranker for Task 6.

- [ ] **Step 1: Write the failing test.**
  `TestServeWiresCostRanker // rec.Rank and rec.RuleAliases are set before the first SyncAll; a fake market update
  triggers one Sync`. Use the package's existing fakes. If the package has no wiring test seam, put the assertion in
  the Task 9 e2e and say so in the commit body.
- [ ] **Step 2: Run** `go test -race ./cmd/...`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./cmd/... && go build ./cmd/...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(serve): rank cost aliases on each market and mix refresh`.

### Task 6: The cost view in the API and MCP

**Files:**
- Modify: `api/openapi.yaml` (`AliasChain`), `internal/api/{aliases,ports,server}.go`, `internal/mcp/read.go`
  (descriptions at `:69-71`, `:97-99`). Regenerate the Go and web clients.
- Test: `internal/api/aliases_test.go`, `internal/mcp/read_test.go`

**OpenAPI:**
- `AliasChain` gains an optional `cost` (`CostView`), present only when the alias strategy is `cost`.
- `CostView` has: `mix {in, out, cache}`, `mix_source` (enum `pinned`, `learned`, `default`), `members[]`, `pick`
  (string) and `reason` (string). Required: `mix`, `mix_source`, `members`, `reason`.
- Each entry of `members[]` is `CostMember`: `ref`; `state` (enum `priced`, `unpriced`, `cooling`, `no-sellers`); and
  the optional `effective_usd_per_mtok`, `discount_pct`, `trend` and `healthy_sellers`. An optional field is absent
  when unknown, never 0.

**Handlers:**
- `GetAliasChain` and `CompileAlias` pass the targets and the cooling map they already compute
  (`aliases.go:214-221,234-241`) to `Ranker.Explain`.
- For a stored alias, the ranking is the same function the reconciler ran, on the same inputs. The view can differ
  from the published chain by at most one market refresh.
- MCP needs no new tool. The descriptions add one clause: "a cost alias also shows each member's effective price,
  discount, trend and healthy sellers, and which member a new session gets now and why."

- [ ] **Step 1: Write the failing tests.**

```go
func TestGetAliasChainCostView(t *testing.T) // fake ranker; cost alias → cost.pick, reason, members in order;
// an unpriced member has no effective_usd_per_mtok key in the JSON
func TestGetAliasChainNoCostViewForPriority(t *testing.T) // priority alias → no "cost" key
func TestCompileAliasCostView(t *testing.T)  // unsaved cost alias with cost_mix → mix_source "pinned"
func TestInspectAliasShowsCostView(t *testing.T) // MCP remora_inspect aliases id=x passes cost through
```

- [ ] **Step 2: Run** `go test -race ./internal/api/ ./internal/mcp/`. Expected: FAIL.
- [ ] **Step 3: Implement**, then `go generate ./internal/api/gen` and `cd web && bun run gen`.
- [ ] **Step 4: Run** the Step 2 command, then `cd web && bun run typecheck && bun run test`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(api): show a cost alias's member prices and current pick`.

### Task 7: Console

**Files:**
- Modify (under `web/src/`): `routes/_app/aliases/-lib/alias-form.ts`, `routes/_app/aliases/$name.tsx`,
  `routes/_app/aliases/-components/ChainPreview.tsx`, `lib/routing.tsx`
- Test: `routes/_app/aliases/-lib/alias-form.test.ts`, `routes/_app/aliases/-route.test.tsx`,
  `routes/_app/aliases/-components/ChainPreview.test.tsx`

**Behaviour:**
- `ALIAS_STRATEGIES` gains `{ id: "cost", label: "Cost", description: "The cheapest member on the market right now; a
  conversation stays unless another is 20 % cheaper." }`. `routing.tsx` gets an icon for it from the existing icon
  set.
- With `cost` selected, the form shows an optional "Token mix" group: a switch "Pin the mix" and three `NumberField`s
  (Input, Output, Cache read; step 0.05, minimum 0). Switched off, the form sends `cost_mix: null`. Switching away
  from `cost` clears it.
- `ChainPreview` (it renders both the saved chain and the compile preview) gets a cost table when `chain.cost` is
  present:
  - Columns: Member, $/1M tokens, Discount, Trend, Healthy sellers, State. An unknown value shows "—", never 0.
  - Above the table, one line: "New sessions go to **{pick}**: {reason}". Below it: "Mix: in {in} · out {out} · cache
    {cache} ({source})".
  - The design uses the existing table pattern on the page, the page's own measure and right alignment. Prices are
    numbers in Latin digits.

- [ ] **Step 1: Write the failing tests.**
  - `alias-form.test.ts`: a loaded `cost` alias with a mix survives a save; switching to `random` drops `cost_mix`.
  - The route test: choosing Cost and pinning `{0.7, 0.1, 0.2}` saves exactly that.
  - `ChainPreview.test.tsx`: the pick line and the reason render; an unpriced row shows "—"; no cost table renders
    without `chain.cost`.
- [ ] **Step 2: Run** `cd web && bun run test`. Expected: FAIL.
- [ ] **Step 3: Implement** with the page's existing Select, NumberField, mutation and toast patterns.
- [ ] **Step 4: Run** `cd web && bun run typecheck && bun run lint && bun run format:check && bun run test && bun run build`.
  Expected: each command exits 0.
- [ ] **Step 5: Commit** `feat(web): cost strategy, token mix and the member price table`.

### Task 8: Docs and the 2026-10-16 spec amendments

**Files:**
- Modify: `README.md` (the routing table and paragraph at `:220-240`),
  `docs/specs/2026-10-16-quota-routing-mcp-design.md` (lines 38, 39–40, 47)

**README:**
- Add a `cost` row: "first pick: the cheapest live member at the alias's token mix (Surplus members by market price;
  other members after, in order); fallback: the rest in that order."
- Add one paragraph: the 7-day learned mix (3:1 under 50 requests, or `cost_mix`), the 20 % stickiness on the
  conversation key, 1 h idle expiry, memory only (a restart costs one cache miss per session), and `priority` without
  prices. A WebSocket session uses the cost order of the last compile, without stickiness.
- Add one sentence on the Surplus floor (see the note below).

**Spec amendments**, a dated note under each line, with text from the new spec's "Reversed" section:

```markdown
  > Amended 2026-12-03 (docs/specs/2026-12-03-cost-surplus-keys-design.md): `cost` is added. It was ruled out for
  > lack of price data; remora now has it.
  > Amended 2026-12-03: `cost` keeps a conversation on its member. Spreading strategies are unchanged.
  > Amended 2026-12-03: kept. Every new poll runs at 5 minutes or slower.
```

- [ ] **Step 1:** Write both edits. The original lines stay as written; only notes are added.
- [ ] **Step 2: Run** `grep -n "Amended 2026-12-03" docs/specs/2026-10-16-quota-routing-mcp-design.md`. Expected: 3
  lines.
- [ ] **Step 3: Commit** `docs: the cost strategy; amend the 2026-10-16 spec where it is reversed`.

**Note: a Surplus floor refusal (`404 minimum_discount_not_met`).**
- If release 2 found that this 404 stops the engine's fallback chain, the request that met it fails, and the client
  gets the mapped error. Nothing reroutes that request.
- Release 2's cooling rule then cools the member for `Retry-After`, or 60 s. The cooler calls `rec.Sync`
  (`serve.go:174-177`), `Filter` drops the member (`desired.go:310-317`), and the next published chain no longer holds
  it. The next request, including a sticky session, goes to the next member in cost order (Task 4, step 4).
- The ranker's pre-filter (zero healthy sellers) also keeps an empty market out of the first pick.
- No discount-floor pre-filter is added: the snapshot's discount is market-wide, not the price that request would
  get, and §3 lists only zero-healthy, cooling and disabled members.
- The delay between the cooling decision and its effect is the known ARM64 lag that release 5 investigates.

### Task 9: e2e, bench, gates and the PR

**Files:**
- Create: `test/e2e/cost_test.go` (`//go:build e2e`)
- Modify: `test/e2e/testdata/remora.yaml`, `test/e2e/compose.yaml` (the release 2 fake-Surplus override, if not
  already set), `tools/bench/remora.yaml`, `tools/bench/compose.yaml`, `tools/bench/run.sh`

**Fixtures:**
- `testdata/remora.yaml` gains a Surplus provider on the fake and an alias:

```yaml
  - {name: cost-e2e, kind: chat, strategy: cost, members: [sur/model-dear, sur/model-cheap, up-a/cost]}
```

- The fake market is scripted at boot through the fake's control API: `model-cheap` at a lower trusted price than
  `model-dear`, both with healthy sellers. Reordering after a refresh is proven in unit tests (Tasks 2–4), because
  `REMORA_SURPLUS_INTERVAL` refuses less than 5 m.

- [ ] **Step 1: Write the tests.**

```go
func TestCostPicksCheapest(t *testing.T) // 3 × cost-e2e, each its own X-Session-ID → served-by sur/model-cheap
func TestCostSticky(t *testing.T)        // two turns with one X-Session-ID → same member both times
func TestCostChainView(t *testing.T)     // GET /api/aliases/cost-e2e/chain → cost.pick "sur/model-cheap", up-a/cost "unpriced",
// no effective_usd_per_mtok on it
func TestCostFirstHeaderNeverReachesUpstream(t *testing.T) // client "X-Remora-First: sur/model-dear" → still cheap;
// no recorded upstream request carries the header
```

- [ ] **Step 2: Run** `make image fakes-image && go test -tags e2e -count=1 ./test/e2e/ -run 'Cost|FirstHeader|Spreads'`.
  Expected: PASS. Prove that `TestCostPicksCheapest` bites: make `Order` return `refs` unchanged, rebuild and rerun.
  The test must FAIL. Then restore `Order`.
- [ ] **Step 3: Bench.** Do this only when the fakes image serves the fake Surplus (release 2). `tools/bench/remora.yaml`
  gains `cost-01`..`cost-10` with `strategy: cost` over four fake-Surplus models. `run.sh` adds, after the spread
  scenario, `reset; run "chat cost c=10" -url "$remora/v1/chat/completions" -model cost-01 -c 10`. Existing labels
  stay unchanged. Run `make bench && make bench`. Gate: the branch's `chat c=10` p99 ≤ `b1` plus the spread between
  the two branch runs. On a failure, profile with `REMORA_PPROF_ADDR` before changing any code.
- [ ] **Step 4: Real smoke** (the spec's Verification rule; manual, never in CI). Ask the owner first, and run it only
  on his word. On his own instance, after deploy, send one `cost` alias request of a few tokens with a Surplus member
  ranked first. Confirm that `x-remora-served-by` names the cheapest member that the chain view shows, and that the
  request log shows a non-null actual charge. Record the outcome in the PR description only, with no host and no key.
- [ ] **Step 5: Gates.** Run `make lint test` (expected: PASS), then the focused e2e from Step 2. The full
  `make image fakes-image e2e` runs once before the PR opens (expected: PASS).
- [ ] **Step 6: Commit** `test(e2e): cost aliases pick the cheapest member and keep the conversation` and
  `perf(bench): a cost-alias scenario`.
- [ ] **Step 7: PR.** Open one PR `cost-strategy` → `main` with: the strategy in one paragraph, the migration, the
  benchmark lines (`PickCostSticky`, `RequestPath` before and after, `chat c=10`, `chat cost c=10`), the smoke result,
  and the "Calls" list from the Self-review.

---

## Self-review

- **Spec coverage.**
  - Name accepted everywhere (API, yaml, importer, UI, MCP): Tasks 1, 6, 7.
  - Ranking, the drops and the degrade to `priority`: Task 2.
  - First member plus fallbacks in cost order: Task 3.
  - Token mix (7 days, under 50 requests → 3:1:0, `cost_mix`): Tasks 1–3.
  - Stickiness (affinity key, 20 %, live check, 1 h, bounded): Task 4.
  - Hot path and bench: Tasks 4 and 9.
  - The alias page and both MCP tools: Tasks 6–7.
  - The Reversed amendments: Task 8.
  - The 404 note: Task 8.
  - The real smoke: Task 9.
- **Calls the spec leaves open (*my call*).**
  - Fallbacks follow the cost order, recompiled on each market and mix refresh, rather than the plan 12 rotation.
  - A session binds to the pick.
  - The cache share is priced at the input price when there is no cache-read quote.
  - `cost_mix` is refused on other strategies.
  - The session cap is 65,536 entries.
  - The mix refreshes hourly.
  - A sweep runs at most once a minute.
- **Open risks.**
  - The learned mix depends on Task 3's rule-id map. It covers only rule ids alive in this process, so history logged
    under a rule id that has since been recreated is not counted.
  - Stats grouped by alias (`internal/api/stats.go:153`) still miss member-rule traffic for spreading and `cost`
    aliases. This gap already exists, and this plan does not fix it.
  - The release 1 and 2 signatures above are assumed.
