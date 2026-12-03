# Surplus Provider Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A first-class provider kind `surplus`: one key, a fixed base URL, a discount floor and zero-data-retention
as provider options. Its market prices, model list and balance are read on a 5-minute schedule. Its real
per-request charge goes into release 1's actual cost, and its direct price into the equivalent. Its errors cool the
right members. The console and MCP show the balance, the market and a Surplus model picker.

**Architecture:** No engine change. The kind compiles to the front door's existing OpenAI-compatible custom provider.
The floor and ZDR become a path prefix on the base URL. `request_path_overrides` sends embeddings and list-models
to the plain `/v1` path. A new package `internal/surplus` holds the market, models and balance worker, and the
charge store the proxy fills. It also holds the cost sources that release 1's feed calls. The proxy gives every
HTTP request its own `x-request-id`, which the front door uses as the log row id. It then reads the upstream charge
header and Surplus's request id from the response, keyed by that id. Cooling learns the upstream error *code*, and a
provider-wide cooldown for 402.

**Tech Stack:** Go 1.27, `net/http`, `crypto/rand`, `golang.org/x/time/rate` (already in `go.sum`; becomes direct),
SQLite migration, oapi-codegen, Bun + Vite + HeroUI v3 (`web/`), Docker Compose e2e with the fakes image.

**Spec:** `docs/specs/2026-12-03-cost-surplus-keys-design.md`, §2 "The Surplus provider" in full, plus Shared
contracts (`0015`, `remora.yaml`, Runtime, API, Verification rule). Surplus API read live 2026-12-03 (facts below).

Engine verified at the pin read from `lab/remora/engines/` (the worktree's submodule is empty). `B/` =
`engines/bifrost`.

## Global Constraints

- **Fakes only in tests.** Every unit and e2e test talks to `test/fakes` or `httptest`. The one real call is Task 11:
  manual, a few tokens, never in CI.
- **No production data.** No test, gate or rehearsal copies, restores or backs up a production store, dump or log
  database. Gates are sized to the diff: unit tests with `-race` per task, the e2e suite once in Task 12.
- **No owner infrastructure or names** in code, fixtures, docs or commit messages. Fixtures use `example.com`-style
  hosts and invented keys (`sk-test-…`).
- **Engines untouched.** If a task needs an engine change, it stops there, is marked "needs engine patch" in the PR
  body, and its fallback (stated in the task) ships instead. This plan designs no engine patch.
- **English** in every file. The one exception: streaming fixtures keep Persian text with ZWNJ (U+200C), compared
  byte for byte (`docs/plans/README.md`, Testing).
- **Never infer zero.** A missing, empty or unparsable charge is `unpriced`. An explicit `0` from Surplus is `exact`
  0. Direct (list) price is never written as the actual.
- **Load on upstreams:** one `GET /api/markets` per interval (shared by all Surplus providers), one
  `GET /v1/payments/balance` per Surplus provider per interval, and one `GET /v1/models` per day.
  `GET /v1/requests/{id}` stays at or below 4/s in total, which is under Surplus's 300/min. No inference request is
  sent to measure anything.
- No engine name in a user-facing string (`AGENTS.md`).
- Tests before code; `go test -race ./...` and `golangci-lint run` green after every task. A task touching
  `api/openapi.yaml` or `web/` also runs `cd web && bun run gen && bun run typecheck && bun run lint && bun run test`.
- Conventional Commits with scopes, one commit per task, bodies cite the engine lines relied on.
- Branch `surplus-provider`, from `main` **after release 1 (`2026-12-03-14-true-cost`) merged**. One PR to `main`.

## Review Focus

1. **The charge join.** Two concurrent requests, a request that fell back from Surplus to another member, and the
   reverse. A charge must land on exactly the engine row of the attempt Surplus served, never on a sibling. Tests:
   Task 5 `TestRequestIDAlwaysRemoras`, `TestChargeKeyedByServedAttempt`; Task 6 `TestActualJoinsFallbackRow`.
2. **A client-sent `x-request-id`.** It reaches the engine today, because `setUpstreamHeaders`
   (`internal/proxy/proxy.go:440-452`) does not drop it, and the engine uses it as the row id (`B/transports/
   bifrost-http/lib/ctx.go:380-386`). Two clients that send the same id would collide on one row id. remora now
   always replaces it. Test: Task 5 `TestRequestIDAlwaysRemoras`.
3. **Migration `0015` rebuilds `providers`** (its `CHECK (kind IN …)` is in `0002_inference_core.sql:3`). The
   migration runs in a transaction with `foreign_keys(1)` (`internal/store/store.go:77,125`). There a plain
   `DROP TABLE providers` cascades to `provider_keys` (`0002:12`) and deletes every key. Test: Task 2
   `TestMigration0015KeepsKeys`.
4. **Late charges.** A stream's charge can arrive after the feed has already written the row as unpriced. Exactly
   one of "priced at ingest" or "settled later" happens, never both and never neither. Test: Task 6
   `TestPendingThenSettleOnce`, `TestChargeBeforeIngest`, `TestActualIdempotentOnRedelivery`.
5. **Provider-wide cooling** (`Target{p, "*"}`) through `Filter`, `Admit`, `Snapshot`, persistence, the API and the
   UI, and its lift when the balance shows credit. Test: Task 7 `TestProviderWideCooling*`.
6. **Floor scope.** `/min{N}` reaches chat and responses only. Embeddings and list-models use the plain path. Test:
   Task 3 `TestSurplusEngineProvider`; e2e `TestSurplusFloorPaths`.

## Facts this plan relies on

Remora:
- Kinds: `internal/store/providers.go:8-27`; API validation `internal/api/providers.go:155-161`; engine mapping and
  `engineBaseURL` (drops only a trailing `/v1`, so `/min30/v1` → `/min30`) `internal/reconcile/desired.go:250-285`.
  Engine keys use the store key id as their id (`desired.go:177`), so a log row's `selected_key_id` names the store key.
- The engine wire struct sends no `request_path_overrides` and no `extra_headers`
  (`internal/engine/bifrost/providers.go:39-60`).
- Proxy: `ResponseHook` (`proxy.go:36-40`) runs in `modifyResponse` after `setRemoraHeaders`, which deletes every
  engine header (`response.go:119-150`, `proxy.go:459-491`). So `x-bifrost-*` values must be read before that, or
  not at all. Served provider/model come from `X-Bifrost-Routing-Info-*` (`response.go:30-32`).
- Cooling: `EventFrom` keeps only 402/429/5xx (`internal/cooling/source.go:24-44`). 402 cools at once, 429 after
  3 in 60 s, and 5xx through a 5-in-60 s breaker for 30 s (`cooling.go:23-37,142-158`). The table is keyed
  `(provider, model)` (`0011_cooling.sql`). `Log.Failure` reads `status_code` and `extra_fields.retry_after_ms`
  from `error_details` (`internal/engine/bifrost/logs.go:280-297`).
- Test base URL precedent: `REMORA_TEST_QUOTA_BASE_URL` (`internal/config/config.go:41,115`); interval precedent
  `REMORA_QUOTA_INTERVAL`, refused below 5m (`config.go:40,67-68,201-205`).
- `GET /api/providers/{name}/models` exists (`api/openapi.yaml:246-269`, `internal/api/providers.go:245-259`) and
  asks the engine (`internal/api/adapters.go:136-145`). The alias editor offers provider names only, with no models
  for API-key providers (`web/src/routes/_app/aliases/$name.tsx:122-136`).

Engine (`B/`):
- Base URL + path: `core/providers/openai/openai.go:111-118`. `GetRequestPath` honours
  `custom_provider_config.request_path_overrides[<request type>]`, and an absolute URL replaces the whole URL
  (`core/providers/utils/utils.go:1991-2020`, `core/schemas/provider.go:627`). Request types: `embedding`,
  `list_models` (`core/schemas/bifrost.go:167,180`).
- Row id: the request id is the caller's `x-request-id`, or a fresh UUID (`transports/bifrost-http/lib/ctx.go:380-386`).
  The logging plugin writes it as the row id. A fallback attempt gets a fresh UUID as its id and the request id as
  `parent_request_id` (`plugins/logging/main.go:2020,2108-2140`; `core/bifrost.go:6219,6307,6447`).
- Provider response headers (filtered of transport and credential names) are forwarded on both non-streamed and
  streamed responses (`transports/bifrost-http/handlers/inference.go:33-37,2363-2366`;
  `core/providers/utils/utils.go:1640-1680`). A provider's `x-request-id` replaces the engine's
  (`lib/responseheaders.go:19-28`).
- **The body charge never reaches remora.** Responses and stream chunks are decoded into `BifrostLLMUsage`, which
  has no `buyer_cost_micro` (`core/schemas/chatcompletions.go:2146-2170`; stream path `openai.go:864-880`). So
  `usage.buyer_cost_micro` is dropped in both shapes. `send_back_raw_response` (`core/schemas/provider.go:650`) is
  config, not a patch, but it is **rejected**. It copies every upstream body into `extra_fields`, which roughly
  doubles response bytes, and the proxy would have to parse that out of every SSE chunk. The header covers
  non-streams, and `/v1/requests/{id}` covers streams.
- Fallback: only `CallerFault` stops the chain (`core/bifrost.go:5874-5910`). A 404 counts as caller fault only
  with a non-empty `param` (`core/failureclass.go:194,318-324`). 402 is `Quota`, 429 is `RateLimit`, 503 is
  `Transient`, and all three fall back (`failureclass.go:268-287`). A 404 whose message says "model … not found"
  is `ModelAccess` and also falls back (`failureclass.go:334-366`).

Surplus (live 2026-12-03; prices are integer micro-USD per 1 M tokens): `GET /api/markets` (public) →
`{"markets":[…]}`, with ids matching `/v1/models`. Fields: `best_*_per_1m`, `direct_*_per_1m`,
`healthy_seller_count`, `best_live_discount_pct` (may be absent), `discount_trend{current_discount_pct,
previous_discount_pct, direction}`, and `providers[]{provider, trusted, best_*_per_1m, healthy_seller_count}`.
`GET /v1/models` → `data[]{id, name, context_length, pricing{prompt, completion, input_cache_read,
input_cache_write}}`, as USD-per-token strings at the direct price. Charge: header `x-si-buyer-cost-micro` (not
on streams), `x-request-id`, and `GET /v1/requests/{id}` (same key, 300/min, schema undocumented). Balance:
`GET /v1/payments/balance` → `credit_balance_usdc` (micro-USD string, net of holds). Floor: path
`/min{N}/v1/…`, N an integer 0–100, not on embeddings. ZDR: path `/zdr`. Errors: `404 minimum_discount_not_met`,
`503 minimum_discount_supply_cooldown` (Retry-After), `503 no_healthy_sellers`, `503 no_healthy_trusted_sellers`,
`402 insufficient_credit`, `402 budget_exceeded`, `429 rate_limit_exceeded`.

## Interfaces consumed (release 1, verified against merged `main` at `v0.9.0`)

```go
// package cost (internal/cost), as merged in release 1 (plus EquivalentSource added in Task 6a)
type Mode string  // ModeMetered, ModeSubscription, ModeFree, ModeSurplus
type State string // StateExact "exact", StateEstimated "estimated", StateUnpriced "unpriced"

// Source reads a provider's real charge for one row; ok=false leaves the row unpriced.
type Source interface {
    Actual(row bifrost.Log) (usd float64, ok bool)
}
// EquivalentSource (added in Task 6a) supplies a provider model's equivalent list price; ok=false falls back to the catalogue.
type EquivalentSource interface {
    Equivalent(provider, model string) (prices.Price, bool)
}
func (p *Pricer) SetSource(m Mode, s Source)
func (p *Pricer) SetEquivalentSource(m Mode, s EquivalentSource) // added in Task 6a

// Settle (added in Task 6a):
// - (*store.Store).SettleRequestCost(ctx, logID, actualUSD, state) (settled bool, err error) updates request_cost + cost_daily in one tx
// - (*stats.Store).SettleActualCost(ctx, logID, actualUSD) error updates minute rollup via unpriced_cost (schema v3)
// - wired into surplus.SettleFunc(ctx, logID, usd, state) in cmd/remora/serve.go
```

Billing mode `surplus` for kind `surplus` is release 1's default by kind (`internal/cost/billing.go`), and `internal/api/billing.go` / `internal/config/file.go` allow `surplus` mode for `kind: surplus` providers in Task 2.

## Interfaces produced (this plan; release 3 consumes `Market`)

```go
// package surplus (internal/surplus)
const DefaultBaseURL = "https://api.surplusintelligence.ai" // host root: /api/markets and /v1 sit beside each other
const MinInterval, DefaultInterval = 5 * time.Minute, 5 * time.Minute

type Quote struct { // one model, trusted sellers only; micro-USD per 1 M tokens, nil = not offered
    Input, Output, CacheRead, CacheWrite *int64
    DirectInput, DirectOutput, DirectCacheRead, DirectCacheWrite *int64 // from /v1/models
    HealthySellers int
    DiscountPct    *float64 // nil = unknown
    Trend          *Trend   // nil = absent
}
type Trend struct{ CurrentPct, PreviousPct float64; Direction string }
type Balance struct{ CreditMicroUSD int64; CheckedAt time.Time; Err string }

type Worker struct{ /* … */ }
func NewWorker(cfg Config, providers func(context.Context) ([]Account, error), log *slog.Logger) *Worker
func (w *Worker) Run(ctx context.Context)              // first read at once, then every cfg.Interval
func (w *Worker) Ready() <-chan struct{}              // closed after the first successful markets read
func (w *Worker) Market(model string) (Quote, bool)   // last good snapshot
func (w *Worker) Markets() (map[string]Quote, time.Time)
func (w *Worker) Models() []string                    // ids from /v1/models, sorted
func (w *Worker) Balance(provider string) (Balance, bool)

type Account struct{ Provider, KeyID, Secret string } // first enabled key of a Surplus provider
type Config struct {
    BaseURL  string        // DefaultBaseURL unless REMORA_TEST_SURPLUS_BASE_URL
    Interval time.Duration // REMORA_SURPLUS_INTERVAL
    Client   *http.Client
    OnCredit func(ctx context.Context, provider string) // balance > 0 read; cooling lifts provider-wide cooldowns
}

// Charges is the proxy↔feed meeting point (Tasks 5, 6).
type Charges struct{ /* … */ }
func NewCharges(baseURL string, secret func(ctx context.Context, keyID string) (string, error), settle SettleFunc,
    isSurplus func(provider string) bool, log *slog.Logger) *Charges
type SettleFunc func(ctx context.Context, logID string, usd float64, state cost.State) error // release 1's Settle
func (c *Charges) Run(ctx context.Context)                                                // the lookup goroutine
func (c *Charges) Wants(provider string) bool                                             // proxy.ChargeSink
func (c *Charges) Seen(reqID, provider, model, upstreamID, keyID string, microUSD *int64) // proxy.ChargeSink
func (c *Charges) Ended(reqID, provider, model string)                                    // proxy.ChargeSink
func (c *Charges) Actual(row bifrost.Log) (float64, cost.State, bool)                     // cost.ActualSource
```

Runtime: `REMORA_SURPLUS_INTERVAL` (default `5m`, refused below `5m`, no `0`), and the test-only
`REMORA_TEST_SURPLUS_BASE_URL` (host root; when set, the engine provider also gets `allow_private_network`).

---

### Task 0: Check release 1's interfaces

- [ ] **Step 1:** On `main` after release 1 merged, read `internal/cost` and `docs/plans/2026-12-03-14-true-cost.md`
  Interfaces. Compare them with "Interfaces consumed" above.
- [ ] **Step 2:** If a name or signature differs, edit this plan to use the real one (one `docs(plans):` commit). If
  release 1 has no `Settle` (or an equivalent row correction), **stop** and add it as Task 6a: a store method that
  updates `request_cost`, `cost_daily` and the minute rollup in one transaction, the same way the feed writes them,
  with a unit test. Do not let late charges stay unpriced silently.
- [ ] **Step 3:** `git checkout -b surplus-provider main`.

### Task 1: The fake Surplus

**Files:**
- Create: `test/fakes/surplus/{fake.go,control.go,fake_test.go}`
- Modify: `test/fakes/main.go` (mount `/s/` and `/_control/surplus/`, reset), `test/fakes/main_test.go`

**Interfaces:** the fake serves, under `/s/{name}` (the "host root" the test override points at):
`GET /api/markets`, `GET /v1/models`, `GET /v1/payments/balance`, `GET /v1/requests/{id}`, and
`POST [/zdr][/min{N}]/v1/chat/completions` (stream and non-stream), `/v1/responses`, `/v1/embeddings`. Every
path it receives is recorded. Control, `POST /_control/surplus/{name}`:

```go
type Script struct {
    Markets   json.RawMessage `json:"markets,omitempty"`   // whole /api/markets body; default: two models
    Models    json.RawMessage `json:"models,omitempty"`
    Balance   *string         `json:"balance,omitempty"`   // credit_balance_usdc; nil = default "5000000"
    Charge    *int64          `json:"charge,omitempty"`    // micro-USD; nil = omit header, body field and /v1/requests value
    ChargeIn  string          `json:"charge_in,omitempty"` // "inline" (default) | "requests" | "none"
    Error     *ScriptedError  `json:"error,omitempty"`     // next N chat calls: status, code, param, retry_after
    MarketsStatus int         `json:"markets_status,omitempty"` // non-zero: /api/markets answers this status
}
// GET /_control/surplus/{name}/paths → received paths in order; /requests → the /v1/requests ids asked
```

Errors use the OpenAI envelope `{"error":{"message","type","code","param"}}`, `param` only when scripted. Stream
fixtures carry Persian text with ZWNJ. `/v1/requests/{id}` answers `{"id":…,"usage":{"buyer_cost_micro":N}}`.
The real schema is undocumented, so the parser in Task 6 also accepts the field at top level and as a string.

- [ ] **Step 1: Write the failing tests.**

```go
func TestSurplusFakeFloorPathRecorded(t *testing.T)   // POST /s/a/min30/v1/chat/completions → 200; paths == ["/min30/v1/chat/completions"]
func TestSurplusFakeInlineCharge(t *testing.T)        // Charge 1234: header x-si-buyer-cost-micro "1234", x-request-id set, body usage.buyer_cost_micro 1234
func TestSurplusFakeStreamCharge(t *testing.T)        // stream: no cost header; final usage chunk carries buyer_cost_micro; ZWNJ bytes intact
func TestSurplusFakeRequestsLookup(t *testing.T)      // ChargeIn "requests": no inline charge; GET /v1/requests/{that id} with the same key → 1234; other key → 401
func TestSurplusFakeScriptedErrors(t *testing.T)      // each spec error: status, code, param absent unless scripted, Retry-After on cooldown
func TestSurplusFakeMarketsPublic(t *testing.T)       // /api/markets without Authorization → 200; /v1/payments/balance without → 401
func TestSurplusFakeReset(t *testing.T)               // POST /_control/reset clears scripts and paths
```

- [ ] **Step 2: Run** `go test -race ./test/fakes/...`. Expected: FAIL (`package surplus` missing).
- [ ] **Step 3: Implement**, mirroring `test/fakes/soniox` (state behind one mutex, `Defaults`, `Reset`).
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `test(fakes): fake Surplus market, balance, charges and errors`.

### Task 2: Kind `surplus` in the store, API and `remora.yaml`

**Files:**
- Create: `internal/store/migrations/0015_surplus.sql`
- Modify: `internal/store/providers.go` (`KindSurplus`, `MinDiscount *int`, `ZDR bool`, read/write),
  `internal/api/providers.go` (`fromGenProvider`, output), `api/openapi.yaml` (`ProviderKind` enum, `Provider.min_discount`,
  `Provider.zdr`), regenerate `internal/api/gen` (`go generate ./internal/api/gen`) and `web/src/client`
  (`cd web && bun run gen`), `internal/config/{ports.go,file.go,plan.go,export.go}`, both `remora.schema.json`
  copies (same bytes), `internal/config/config.go` (`REMORA_SURPLUS_INTERVAL`, `REMORA_TEST_SURPLUS_BASE_URL`),
  `README.md` (runtime table)
- Test: `internal/store/{store,inference}_test.go`, `internal/api/providers_test.go`,
  `internal/config/{file,service,schema,config}_test.go`

`0015_surplus.sql`: a rebuild that keeps keys and triggers, inside the runner's transaction:

```sql
CREATE TABLE providers_new (
  name                  TEXT PRIMARY KEY,
  kind                  TEXT NOT NULL CHECK (kind IN ('builtin','openai-compatible','typesafe-compatible','soniox','surplus')),
  type                  TEXT NOT NULL DEFAULT '',
  base_url              TEXT NOT NULL DEFAULT '',
  allow_private_network INTEGER NOT NULL DEFAULT 0,
  min_discount          INTEGER NULL CHECK (min_discount BETWEEN 0 AND 100),
  zdr                   INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
INSERT INTO providers_new (name, kind, type, base_url, allow_private_network, created_at, updated_at)
  SELECT name, kind, type, base_url, allow_private_network, created_at, updated_at FROM providers;
CREATE TEMP TABLE provider_keys_copy AS SELECT * FROM provider_keys;
DROP TABLE provider_keys;   -- first: dropping providers with foreign_keys on would cascade-delete the keys
DROP TABLE providers;
ALTER TABLE providers_new RENAME TO providers;
-- 0002_inference_core.sql:10-17, plus any column 0014 added (check sqlite_schema first)
CREATE TABLE provider_keys (
  id       TEXT PRIMARY KEY,
  provider TEXT NOT NULL REFERENCES providers(name) ON DELETE CASCADE,
  name     TEXT NOT NULL,
  secret   BLOB NOT NULL,
  enabled  INTEGER NOT NULL DEFAULT 1,
  UNIQUE (provider, name)
) STRICT;
INSERT INTO provider_keys SELECT * FROM provider_keys_copy;
DROP TABLE provider_keys_copy;
-- the six generation triggers of 0010 for providers and provider_keys, verbatim
```

Before writing it, run `sqlite3 <a fresh test db> "SELECT name, sql FROM sqlite_schema WHERE sql LIKE '%providers%'"`
on a db migrated to `0014`. Any other table or trigger that references `providers` or `provider_keys` (including
release 1's) is recreated the same way. Triggers are dropped before the copy and recreated after it, so the store
generation does not move; the data is unchanged.

Validation (API and file, one message each):
- `kind: surplus` takes no `type` and no `base_url` (`a surplus provider takes no base_url; its address is fixed`).
- `min_discount` is an integer 0–100, and only on `surplus` (`min_discount is only for surplus providers`).
  `0` and omitted are both stored as `NULL` ("none").
- `zdr` only on `surplus`.
- Config: `REMORA_SURPLUS_INTERVAL` accepts a duration ≥ 5m and refuses anything else, `0` included, with
  `REMORA_SURPLUS_INTERVAL: want a duration of at least 5m`.

- [ ] **Step 1: Write the failing tests.**

```go
func TestMigration0015KeepsKeys(t *testing.T)        // db at 0014 with 2 providers × 2 keys → Open → same keys (ids, sealed secrets), same generation, kind surplus insertable
func TestMigration0015ForeignKeysIntact(t *testing.T) // after 0015: PRAGMA foreign_key_check empty; deleting a provider still cascades to its keys
func TestPutProviderSurplusFields(t *testing.T)      // min_discount 30, zdr true round-trip; nil stays nil
func TestFromGenProviderSurplus(t *testing.T)        // ok: {kind surplus, keys}; 400s: base_url, type, min_discount 101/-1, min_discount on openai-compatible, zdr on builtin
func TestValidateSurplusFile(t *testing.T)           // same rules from remora.yaml, error paths name providers[i].min_discount
func TestPlanSurplusChange(t *testing.T)             // min_discount 30 → 40 is an update; omitted vs 0 is no change
func TestExportSurplus(t *testing.T)                 // exports kind, min_discount (omitted when none), zdr (omitted when false); no base_url
func TestConfigSurplusInterval(t *testing.T)         // "" → 5m; "10m" ok; "4m", "0", "x" → error text above
func TestOpenAppliesMigrations(t *testing.T)         // count +1
```

- [ ] **Step 2: Run** `go test -race ./internal/store/ ./internal/api/ ./internal/config/`. Expected: FAIL.
- [ ] **Step 3: Implement.** The importer (`internal/importer/omniroute`) keeps mapping Surplus-like upstreams to
  `openai-compatible`; it is not touched.
- [ ] **Step 4: Run** the same command and `cd web && bun run gen && bun run typecheck`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(store): surplus provider kind with min_discount and zdr` (body: why the table is
  rebuilt and why keys are copied first).

### Task 3: The engine provider for kind `surplus`

**Files:**
- Modify: `internal/reconcile/desired.go` (`engineProvider` case `store.KindSurplus`), `internal/reconcile/reconcile.go`
  (field `SurplusBaseURL string`), `internal/engine/bifrost/providers.go` (`Provider.RequestPathOverrides
  map[string]string` → `custom_provider_config.request_path_overrides`), `cmd/remora/serve.go` (set the field)
- Test: `internal/reconcile/reconcile_test.go`, `internal/engine/bifrost/client_test.go`

**Step 1 first — settle ZDR + floor composition.** Read Surplus's docs (`/llms-full.txt` on its site, one fetch)
for the ZDR path and its order with `/min{N}`. Then apply the first outcome that holds:
(a) The order is documented: compose it exactly that way, and write the doc line in the commit body.
(b) ZDR is documented only as a header: send it through `network_config.extra_headers` (add the field to the wire
    struct; the engine already accepts it, `B/core/schemas/provider.go:68`).
(c) Not documented: refuse `zdr: true` together with `min_discount > 0` in Task 2's validation
    (`zdr and min_discount cannot be combined yet`), and use the plain `/zdr` prefix alone.

Mapping (`root` = `r.SurplusBaseURL`, default `surplus.DefaultBaseURL`):
- `BaseType "openai"`. `BaseURL = root + prefix`, where `prefix` comes from `zdr` and `min_discount` as settled
  above. The engine appends `/v1/<endpoint>` (`openai.go:117`).
- `RequestPathOverrides = {"embedding": root + zdrPrefix + "/v1/embeddings", "list_models": root + zdrPrefix +
  "/v1/models"}`, absolute URLs (`utils.go:2009-2012`). Embeddings have no floor, and the models list must not depend
  on a floor path existing.
- `AllowPrivateNetwork = r.SurplusBaseURL != surplus.DefaultBaseURL` (test override only). A surplus provider
  never stores the flag.
- `surplus` is not a builtin name, and it must not take one (same check as openai-compatible, `desired.go:262`).

- [ ] **Step 2: Write the failing tests.**

```go
func TestSurplusEngineProvider(t *testing.T) // table: none → base root, overrides plain; min 30 → base root+"/min30",
// embedding/list_models still plain; zdr → as settled in Step 1; test override → AllowPrivateNetwork true
func TestSync_KindChangeInPlace(t *testing.T) // stored openai-compatible "sp" with base_url → PutProvider kind surplus, no base_url →
// one engine update for "sp" (no delete/create), its keys kept, alias rules unchanged
func TestProviderWireRequestPathOverrides(t *testing.T) // bifrost: overrides marshal under custom_provider_config; nil omitted
```

- [ ] **Step 3: Run** `go test -race ./internal/reconcile/ ./internal/engine/bifrost/`. Expected: FAIL.
- [ ] **Step 4: Implement.** If `TestSync_KindChangeInPlace` shows a delete and re-create, make the reconciler
  update in place; the rollout note relies on that.
- [ ] **Step 5: Run** the same command. Expected: PASS.
- [ ] **Step 6: Commit** `feat(reconcile): surplus kind compiles to a floored custom provider` (body: path overrides,
  ZDR outcome, engine lines).

### Task 4: Market, models and balance worker

**Files:**
- Create: `internal/surplus/{worker.go,market.go,balance.go}` and `_test.go`
- Modify: `cmd/remora/serve.go` (start after the reconciler's first sync, like the quota worker
  `serve.go:215-226`)
- Test: `internal/surplus/{worker,market}_test.go`

Behaviour:
- `providers(ctx)` lists Surplus providers with their first enabled key. With none, `Run` sleeps one interval and
  asks again. It makes no reads.
- Each tick: `GET {root}/api/markets` (no key, one call), then per provider `GET {root}/v1/payments/balance`, 2 s
  apart (`quota.Spacing`). `/v1/models` runs when the last good list is older than 24 h, with the first provider's
  key. The first tick runs at once, and `Ready()` closes after the first good markets read.
- Market parse: per model, every price class is the minimum over `providers[]` with `trusted: true` and
  `healthy_seller_count > 0`; `HealthySellers` is their sum. A model with no healthy trusted provider keeps nil
  prices and 0 sellers. `DiscountPct` = `best_live_discount_pct` when present, else nil. `best_trusted_offer_discount_pct`
  is not used: it is the best offer, not the live discount. Direct prices: from `/v1/models` when known, else the
  market's `direct_*_per_1m`. Unknown fields are ignored. A body that does not parse is a failed read.
- Last good: a failed or non-2xx read keeps the previous snapshot and records `err` and `at` (shown by Task 8).
  The interval stays fixed, which is already the anti-goal's ceiling.
- Balance: `credit_balance_usdc` parsed as int64 micro-USD. A balance > 0 calls `OnCredit(provider)`.

- [ ] **Step 1: Write the failing tests.**

```go
func TestMarketTrustedBest(t *testing.T)        // providers [{trusted, in 900}, {untrusted, in 500}, {trusted, 0 sellers, in 100}] → Input 900, sellers = trusted healthy sum
func TestMarketMissingDiscountIsNil(t *testing.T)
func TestWorkerKeepsLastGood(t *testing.T)      // good read, then 500, then garbage → Market unchanged, Err set
func TestWorkerNoProvidersNoReads(t *testing.T) // fake counts zero calls
func TestWorkerSchedule(t *testing.T)           // fake clock: 3 ticks → 3 markets, 3×N balances, 1 models read
func TestWorkerReadyAfterFirstGood(t *testing.T)
func TestBalanceCreditCallsOnCredit(t *testing.T) // "0" → no call; "1500000" → one call
```

- [ ] **Step 2: Run** `go test -race ./internal/surplus/`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(surplus): market, models and balance on a five-minute schedule`.

### Task 5: The proxy captures the charge

**Files:**
- Create: `internal/proxy/charge.go`
- Modify: `internal/proxy/proxy.go` (`rewrite`, `modifyResponse`, field `Charges ChargeSink`), `cmd/remora/serve.go`
- Test: `internal/proxy/charge_test.go`, `internal/proxy/proxy_test.go`

**Decision — the join.** The proxy sets `x-request-id` to `rand.Text()` (`crypto/rand`) on every HTTP request it
forwards, and keeps the id in `reqInfo`. The engine logs the first attempt under that id, and a fallback attempt
with that id as `parent_request_id` (facts above). In `modifyResponse`, before `setRemoraHeaders` deletes the engine
headers, the proxy reads:
- the served engine provider and model (`X-Bifrost-Routing-Info-Provider` / `-Model`);
- `x-si-buyer-cost-micro` (parsed as a non-negative int64; anything else = unknown);
- `x-request-id`. When it differs from remora's own id, it is Surplus's. The engine's tracing middleware sets its
  own `x-request-id` before the handler runs (`B/transports/bifrost-http/handlers/middlewares.go:2660`, handler at
  `:2825`). The handler then `Set`s the provider's headers over it (`inference.go:33-37,2363-2366`), so Surplus's
  id wins. `restoreCorrelationHeaders` (`middlewares.go:107-120`) runs only after a recovered panic.

It then calls `Charges.Seen(reqID, provider, model, upstreamID, "", cost)` when the served provider is a Surplus
provider (`ChargeSink.Wants(provider)`). On the feed side, a row matches when `(row.ParentRequestID or row.ID,
row.Provider, row.Model)` equals the captured key **and the row's status is `success`**. A request has at most one
successful attempt (the engine stops at the first success, `B/core/bifrost.go:5874-5910`), and the proxy only sees
a charge on a successful response. So the triple names exactly one row, even if a chain repeated a target. The key
id comes from the row (`selected_key_id`), not the proxy, so `Seen` leaves it empty.

Why not the alternatives. Reading the charge from the log row would need the engine to store provider headers,
and its logging plugin does not (`rg ProviderResponseHeaders B/plugins/logging` finds nothing). Matching by time
and model is ambiguous under concurrency.

Both shapes record the upstream id at headers time. A non-stream without the cost header, and every stream, has
the charge unknown. When the body hits EOF (or the client goes away), the body wrapper calls
`Charges.Ended(reqID, provider, model)`. That marks the response finished, and Task 6 looks the charge up once
the feed has also delivered the row. WebSocket sessions get no id (one handshake serves many responses), so their
Surplus rows stay `unpriced`. That is stated in the README Surplus section.

```go
type ChargeSink interface {
    Wants(engineProvider string) bool
    Seen(reqID, engineProvider, model, upstreamID, keyID string, microUSD *int64)
    Ended(reqID, engineProvider, model string)
}
```

- [ ] **Step 1: Write the failing tests.**

```go
func TestRequestIDAlwaysRemoras(t *testing.T)        // client sends x-request-id "dup" twice → upstream sees two distinct remora ids, never "dup"
func TestChargeKeyedByServedAttempt(t *testing.T)    // fake front door answers routing provider "sp", model "m", x-si-buyer-cost-micro 1500,
// x-request-id "up-1" → Seen(id, "sp", "m", "up-1", "", 1500); client never sees x-bifrost-*
func TestChargeUnknownValues(t *testing.T)           // header "", "abc", "-1", "1.5" → microUSD nil; "0" → 0
func TestChargeNotSurplus(t *testing.T)              // Wants false → no Seen
func TestUpstreamIDEqualToOursIsNone(t *testing.T)   // x-request-id echoes remora's id → upstreamID ""
func TestStreamEndedCallsEnded(t *testing.T)         // SSE body read to EOF → Ended once; client cancel mid-stream → Ended once
func TestNonStreamWithoutHeaderEnded(t *testing.T)   // JSON 200 with no cost header → Seen(…, nil) then Ended once; with header → Ended too (no-op downstream)
func TestWSHandshakeHasNoRequestID(t *testing.T)
```

- [ ] **Step 2: Run** `go test -race ./internal/proxy/`. Expected: FAIL.
- [ ] **Step 3: Implement.** `x-request-id` is dropped in `setUpstreamHeaders` (all routes) and set in `rewrite` (HTTP
  only). The capture is a few header reads with no allocation on the non-Surplus path. Check `bench_test.go` stays
  within noise (`go test -run x -bench Proxy ./internal/proxy/` before and after).
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(proxy): own the upstream request id and capture Surplus charges` (body: the join and
  the engine lines).

### Task 6: The real-charge and equivalent sources

**Files:**
- Create: `internal/surplus/{charges.go,lookup.go,equivalent.go}` and their `_test.go`
- Modify: `cmd/remora/serve.go` (build `Charges`, register with release 1's `Calculator`, `px.Charges`)
- Test: `internal/surplus/{charges,lookup,equivalent}_test.go`

Behaviour of `Charges` (one mutex; an entry lives 15 min after `Seen`, then expires):
- `Actual(row)` for a Surplus provider row (`Calculator.Register(isSurplus, charges, equiv)`) is **idempotent per
  row id**. The feed re-delivers rows inside its replay window and retries failed ingests
  (`internal/stats/rollup.go:47-48`, `feed.go:192-209`), so the entry stays until expiry, and every call for the
  same row returns the same answer:
  - row status not `success` → `ok false` (release 1's rule for errors applies);
  - entry with a charge → `(micro/1e6, exact, true)`;
  - entry without a charge yet → `(0, unpriced, true)`; the entry remembers `row.ID` and `row.SelectedKeyID`;
  - no entry (WebSocket, restart, expiry) → `(0, unpriced, true)`.
- **Lookup trigger: both known.** A job is queued once the entry has an upstream id, no charge, `Ended`, and a row
  (id and key id). The last two arrive in either order. So every stream, and every non-stream without the header,
  is settled through `Calculator.Settle`. This is the main path, not an edge case.
- Lookup (`lookup.go`): a bounded queue (1024) drained by one goroutine through `rate.NewLimiter(rate.Every(250 *
  time.Millisecond), 1)`. The first try is 2 s after the job is queued (Surplus settles the charge after the
  response). It calls `GET {root}/v1/requests/{upstreamID}` with the secret of the row's `selected_key_id`, read
  from the store at that moment. On 404, 429 or 5xx it retries once after 10 s, then gives up.
  The parser accepts `buyer_cost_micro` at `usage.buyer_cost_micro`, at the top level, or under `data`, as an
  integer or a numeric string, and treats anything else as unknown. A full queue or a give-up leaves the row
  `unpriced` and logs one debug line. Nothing blocks the feed or the proxy.
- A found charge calls `Calculator.Settle(rowID, usd, exact)` exactly once and is kept on the entry, so a later
  re-delivered row reads `exact` too.
- After a restart, in-memory entries are gone and those rows stay `unpriced` (anti-goal: never guessed).
- `Equivalent(provider, model)` = the direct price from the worker's last good `/v1/models` `pricing` (USD/token ×
  1e6). `ok false` when the model is not in the list, and then release 1's catalogue lookup applies.

- [ ] **Step 1: Write the failing tests.**

```go
func TestChargeBeforeIngest(t *testing.T)       // Seen with 1500 → Actual(row) == 0.0015, exact; same row again → same answer; no lookup
func TestActualIdempotentOnRedelivery(t *testing.T) // pending: three Actual calls for one row → one job; after Settle, Actual → exact
func TestPendingThenSettleOnce(t *testing.T)     // Seen(nil)+Ended, then Actual → one job → 900 → Settle(rowID, 0.0009, exact) exactly once
func TestRowBeforeEnded(t *testing.T)            // Actual before Ended → no job yet; Ended → one job
func TestNonStreamMissingHeaderLooksUp(t *testing.T) // Seen(nil) non-stream + Ended + row → one lookup
func TestActualJoinsFallbackRow(t *testing.T)    // row{ID "f1", ParentRequestID "r1", Provider "sp", Model "m"} matches Seen("r1","sp","m");
// row{ID "r1", Provider "other"} (the failed first attempt) does not
func TestLookupParsesShapes(t *testing.T)        // usage int, top-level string "900", data.buyer_cost_micro, {} → unknown, "x" → unknown
func TestLookupRateAndQueue(t *testing.T)        // fake clock: 10 jobs → ≤ 4 requests/s; 1025th job dropped and row stays unpriced
func TestLookupUsesRowKey(t *testing.T)          // Authorization is the secret of selected_key_id
func TestLookupGivesUpAfterOneRetry(t *testing.T)
func TestEquivalentDirectPrice(t *testing.T)     // pricing {prompt "0.000003", completion "0.000015", input_cache_read "0.0000003"} → 3, 15, 0.3; unknown model → ok false
```

- [ ] **Step 2: Run** `go test -race ./internal/surplus/`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/surplus/ ./cmd/remora/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(surplus): real charge from inline header or request lookup, direct price as equivalent`.

### Task 7: Errors → cooling

**Files:**
- Modify: `internal/engine/bifrost/logs.go` (`func (l Log) FailureCode() string` reads `error.code`),
  `internal/cooling/{source.go,cooling.go}`, `internal/alias` (`const AnyModel = "*"`), `api/openapi.yaml`
  (`Cooling.model` description: `"*"` = every model of the provider), `cmd/remora/serve.go`
  (`cooling.Config.ProviderWide` = is-Surplus lookup; `surplus.Config.OnCredit` → `cooler.Lift`)
- Test: `internal/engine/bifrost/logs_test.go`, `internal/cooling/{source,cooling}_test.go`

Table (the code is matched first, before the status-code rules):

| row | event | cooling |
|---|---|---|
| 404 `minimum_discount_not_met` | kept (today `EventFrom` drops 404) | member, `RetryAfter` else 60 s, at once |
| 503 `minimum_discount_supply_cooldown`, `no_healthy_sellers`, `no_healthy_trusted_sellers` | kept | member, `RetryAfter` else 60 s, at once (not the 5-in-60 s breaker) |
| 402 on a provider where `ProviderWide(provider)` | kept | `Target{provider, "*"}` for 5 min; `Lift` when a later balance read shows credit |
| 402 elsewhere, 429, other 5xx | unchanged | unchanged |

Provider-wide reach: `Filter` and `Admit` treat a member as cooling when `cooling[t]` or `cooling[{t.Provider, "*"}]`
is set, and the "everything cooling → keep the chain" rule still applies (`cooling.go:231-252`). `Snapshot` and
persistence carry the `"*"` row as is (PK `(provider, model)` holds it). `Expire` treats it like any row. `Lift(ctx,
t)` removes it and recompiles, and only rows whose start is before the balance read time are lifted.

- [ ] **Step 1: Write the failing tests.**

```go
func TestFailureCode(t *testing.T)                    // error_details {"error":{"code":"no_healthy_sellers"}} → code; absent → ""
func TestEventFromSurplus404(t *testing.T)            // 404 minimum_discount_not_met → event; 404 other code → none (unchanged)
func TestObserveSurplus503CoolsAtOnce(t *testing.T)   // one 503 no_healthy_sellers, RetryAfter 0 → cooling 60 s; RetryAfter 20 s → 20 s
func TestProviderWideCoolingFilter(t *testing.T)      // 402 on "sp" → Filter([sp/a, sp/b, x/c]) == [x/c]; on all-sp chain → chain kept
func TestProviderWideCoolingAdmitAndSnapshot(t *testing.T)
func TestProviderWideCoolingPersists(t *testing.T)    // SaveCooling/LoadCooling round-trip of {sp, "*"}
func TestProviderWideCoolingLift(t *testing.T)        // Lift after a balance read → member back, apply called once
func TestNonSurplus402Unchanged(t *testing.T)         // ProviderWide false → member cooling as before
```

- [ ] **Step 2: Run** `go test -race ./internal/cooling/ ./internal/engine/bifrost/`. Expected: FAIL.
- [ ] **Step 3: Implement.** The web side of `"*"` is Task 9.
- [ ] **Step 4: Run** the same command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(cooling): cool Surplus members on market errors and the whole provider on 402`.

### Task 8: Management API and MCP

**Files:**
- Modify: `api/openapi.yaml`, `internal/api/{providers.go,quota.go,aliases.go,adapters.go,ports.go}`,
  `internal/mcp/read.go` (descriptions only), regenerate `internal/api/gen` and `web/src/client`
- Test: `internal/api/{providers,quota,aliases}_test.go`, `internal/mcp/read_test.go`

Contract:
- `GET /api/providers/{name}/market` (`getProviderMarket`, scope read) → `ProviderMarket{fetched_at (nullable),
  error (nullable), models: [MarketModel]}`. `MarketModel{model, input, output, cache_read, cache_write,
  direct_input, direct_output, direct_cache_read, direct_cache_write, healthy_sellers, discount_pct, trend
  {current_pct, previous_pct, direction}}`; prices in USD per 1 M tokens; every price, `discount_pct` and `trend` nullable. 404 for a
  provider that is not Surplus. 200 with empty `models` before the first read.
- `GET /api/providers/{name}/models`: same shape as today; for kind `surplus` the source is `Worker.Models()`
  instead of the engine.
- `GET /api/quota` gains `balances: [QuotaBalance{provider, credit_usd, checked_at, error (nullable)}]`, required,
  `[]` with no Surplus provider. The `provider` filter applies. An external health check reads it.
- `ChainTarget` gains `market: MarketModel` (optional), filled for members of a Surplus provider with a snapshot.
  This covers `remora_alias_compile` (`CompileAlias`) and `remora_inspect` aliases (compiled chain).
- `Provider` output carries `min_discount`, `zdr` (Task 2) and, for surplus, `balance_usd` (nullable).
  `remora_inspect providers` shows them.
- No new MCP tool. `remora_inspect` and `remora_alias_compile` descriptions mention the market and balance.

- [ ] **Step 1: Write the failing tests.**

```go
func TestGetProviderMarket(t *testing.T)          // surplus with snapshot → models in USD/1M (900 micro → 0.0009); non-surplus → 404; before read → 200, empty, fetched_at null
func TestGetProviderModelsSurplus(t *testing.T)   // returns "sp/<id>" from the worker, engine not called
func TestGetQuotaBalances(t *testing.T)           // one surplus provider → balances [{sp, 1.5, …}]; filter provider=other → []
func TestCompileAliasMarket(t *testing.T)         // [sp/m, up-a/m] → targets[0].market set, targets[1].market absent
func TestInspectToolDescriptions(t *testing.T)    // mention market and balance
```

- [ ] **Step 2: Run** `go test -race ./internal/api/ ./internal/mcp/`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the same command, then `cd web && bun run gen && bun run typecheck && bun run lint && bun run test`.
  Expected: PASS.
- [ ] **Step 5: Commit** `feat(api): Surplus market, models, balances and chain prices`.

### Task 9: Console

**Files (under `web/src/routes/_app/`):**
- Modify: `providers/-lib/{provider-form,providers-list}.ts`, `(overview)/-lib/overview.ts` (both group kinds),
  `providers/-components/{ProviderForm,ProviderCards,SpecSheet}.tsx`,
  `quota/index.tsx`, `quota/-components/` (a `SurplusBalance` row beside `ProviderQuota`),
  `aliases/$name.tsx` (options), `aliases/-components/{MemberList,ChainPreview}.tsx`
- Test: the matching `*.test.ts(x)` and `-route.test.tsx` files

Behaviour:
- Provider form: kind "Surplus" (grouped with API key providers). It has no base URL field, a "Minimum discount" number
  field (0–100, empty = none) with the line "Requests above this price are refused instead of billed; embeddings
  are not floored", and a "Zero data retention" switch (hidden or disabled per Task 3's outcome).
- Provider card and detail: balance (USD, two decimals; "Unknown" when never read), floor ("No floor" / "30 % off
  or better"), market read time, and the last read error when there is one.
- Quota page: a "Balances" section above subscription quota, one row per Surplus provider.
- Alias editor: for each Surplus provider, `getProviderModels` feeds `ModelSource.models`, so "Provider models" lists
  `sp/<id>` searchably in the existing `AddCombo`. Chain preview shows each Surplus member's effective input/output
  price and healthy sellers from `ChainTarget.market`.
- Cooling `"*"`: `coolingRefs` treats `provider/*` as covering every `provider/<model>` member, labelled "whole
  provider (no credit)".
- Copy: plain words, no engine name.

- [ ] **Step 1: Write the failing tests.** Form: kind surplus sends no `base_url`, sends `min_discount: 30`, and an
  empty field sends none. Card: balance and floor text. Quota route: balances section renders from `balances`.
  Alias route: typing a model id lists `sp/<id>` from a mocked `getProviderModels`. MemberList: a `sp/*` cooling
  marks `sp/m` cooling.
- [ ] **Step 2: Run** `cd web && bun run test`. Expected: FAIL.
- [ ] **Step 3: Implement** with the existing components (HeroUI `NumberField`, `Switch`, the page's query and toast
  patterns).
- [ ] **Step 4: Run** `cd web && bun run typecheck && bun run lint && bun run format:check && bun run test && bun run build`.
  Expected: every command exits 0.
- [ ] **Step 5: Commit** `feat(web): Surplus provider form, balance, market prices and model picker`.

### Task 10: End to end against the fake

**Files:**
- Create: `test/e2e/surplus_test.go`, `internal/surplus/errors.go` (finding comment)
- Modify: `test/fakes/surplus/fake.go` (default 404 body as documented)
- Modify: `test/e2e/compose.yaml` (`REMORA_TEST_SURPLUS_BASE_URL: http://fakes:9090/s/a`), `test/e2e/testdata/remora.yaml`

```yaml
  - {name: sp, kind: surplus, min_discount: 30, keys: [{name: main, value: env:E2E_UPSTREAM_KEY}]}
  - {name: sp-plain, kind: surplus, keys: [{name: main, value: env:E2E_UPSTREAM_KEY}]}
# aliases
  - {name: sp-chat, kind: chat, members: [sp/m1, up-a/m1]}
```

**The 404 `param` question (spec "left to the builder").** Before writing `TestSurplusFloorFallback`, read Surplus's
error documentation (`/llms-full.txt`, error section) for the 404 body, and set the fake's default 404 to match.
Task 11 settles it for real: its `min_discount: 100` call returns the 404 with no tokens billed. Write the finding,
dated, as a comment block in `internal/surplus/errors.go` (the cooling code table lives there).
- **No `param`:** the engine does not class it as caller fault (`B/core/failureclass.go:318-324`). The same request
  is served by `up-a/m1` (`x-remora-fallback: true`), and `sp/m1` cools for 60 s.
- **With `param`:** it is caller fault and fallback stops (`B/core/bifrost.go:5900-5906`). The client gets the 404,
  and the cooling from the log row moves the *next* request on; the test asserts exactly that. This is the spec's
  *my call*. Same-request fallback would need an engine patch: write "needs engine patch" in the PR body and do not
  design it here.

- [ ] **Step 1: Write the tests.**

```go
func TestSurplusFloorPaths(t *testing.T)        // chat via sp → fake path /min30/v1/chat/completions; embeddings via sp → /v1/embeddings;
// sp-plain chat → /v1/chat/completions; the engine's model list for sp hits /v1/models, never /min30/v1/models
func TestSurplusInlineCharge(t *testing.T)      // charge 1500 → within 10 s GET /api/logs/{id} shows actual 0.0015 exact, equivalent from direct price
func TestSurplusStreamChargeByLookup(t *testing.T) // stream, charge_in "requests" → fake saw GET /v1/requests/<its id> → actual exact
func TestSurplusNonStreamChargeByLookup(t *testing.T) // non-stream, charge_in "requests" → same
func TestSurplusNoChargeIsUnpriced(t *testing.T)   // charge_in "none" → actual unpriced, never 0
func TestSurplusErrorsCool(t *testing.T)        // 503 no_healthy_sellers → sp/m1 in /api/cooling; 402 insufficient_credit → sp/* cooling;
// the next balance read with credit lifts it
func TestSurplusMarketAndBalance(t *testing.T)  // /api/providers/sp/market lists the fake's models; /api/quota balances has sp
func TestSurplusFloorFallback(t *testing.T)    // alias sp-chat, fake's first answer 404 minimum_discount_not_met: as the finding above decides
```

- [ ] **Step 2: Run** `make image fakes-image && go test -tags e2e -count=1 -run 'TestSurplus' ./test/e2e/`.
  Expected: PASS.
- [ ] **Step 3: Commit** `test(e2e): Surplus provider against the fake, floor refusal fallback`.

### Task 11: One real smoke call (manual, not in CI)

Run once, by the owner or with his word, on a local build with a real Surplus key from the environment. Not
scripted into CI and not committed with output.

- [ ] **Step 1:** `REMORA_DATA=$(mktemp -d) go run ./cmd/remora serve` with one provider
  `{name: sp, kind: surplus, keys: [{name: main, value: env:SURPLUS_KEY}]}` and one Surplus model the market lists.
- [ ] **Step 2:** One non-stream chat, `max_tokens: 8`. Check: `x-si-buyer-cost-micro` reached the proxy (debug log),
  and the log row shows `actual` exact and equal to the header ÷ 1e6.
- [ ] **Step 3:** One stream, `max_tokens: 8`. Check: one `GET /v1/requests/{id}` was made and `actual` is settled.
  Record the response's JSON shape and update the parser and the fake if it differs. Also record whether Surplus
  echoes the caller's `x-request-id`. If it does, Task 5's "equal to ours → none" rule would drop a valid id; then
  switch that rule to "absent → none" in a `fix(proxy):` commit.
- [ ] **Step 4:** Set `min_discount: 100` and send one chat. Expect a 404 `minimum_discount_not_met` with no charge.
  Record whether the body has `param` (Task 10).
- [ ] **Step 5:** Check `/api/quota` balances against the dashboard. Total cost: a few thousand tokens at most.
- [ ] **Step 6:** Put the findings (no key, no host beyond Surplus's public API, no account id) in the PR body, and
  apply any parser or fake fix as a `fix(surplus):` commit.

### Task 12: Gates and the PR

- [ ] **Step 1:** `make lint test`. Expected: PASS.
- [ ] **Step 2:** `make image fakes-image e2e`. Expected: PASS, the whole suite.
- [ ] **Step 3:** One PR `surplus-provider` → `main` with: what the kind does, the join decision, the body-charge
  finding, the ZDR outcome, the 404 `param` finding, the smoke results, and the rollout note below.

## Rollout note (PR body and CHANGELOG via the commit, not hand-edited)

An existing `openai-compatible` provider that points at Surplus moves by configuration only. Change its entry in
`remora.yaml` and keep its **name**, so aliases, keys, cooling and cost history stay attached:

```yaml
# before
  - {name: surplus, kind: openai-compatible, base_url: https://api.surplusintelligence.ai/v1, keys: [{name: main, value: env:SURPLUS_KEY}]}
# after
  - {name: surplus, kind: surplus, min_discount: 30, keys: [{name: main, value: env:SURPLUS_KEY}]}
```

Then `remora apply remora.yaml` (plan shows one provider update). `TestSync_KindChangeInPlace` proves the engine
provider is updated in place. Before deploying, copy the store file aside (`$REMORA_DATA/remora.db`, seconds), as
the spec's Process says. The engine log database is not copied. The first market read happens within seconds of
boot. Until then, the market and balance read as unknown.

## Self-review

- **Spec §2 coverage.** Kind and options: 2–3. Market, models and balance worker (5 min, last good, boot read,
  interval floor): 2, 4. Real charge (inline header; lookup for streams and header-less non-streams; else
  unpriced): 5–6. Equivalent from direct price: 6. Errors and cooling, including provider-wide 402: 7. 404 `param`:
  10, 11. Balance in `/api/quota` and on the Quota page: 8–9. Provider card and model picker: 9. `market` and
  `models` endpoints: 8. MCP: 8. `remora.yaml`: 2. Fake: 1. Smoke: 11.
- **Spec points found infeasible without an engine patch.**
  - `usage.buyer_cost_micro` in the body, streamed or not, never reaches remora (the facts above). Non-streams use
    the header and streams use `/v1/requests`. The spec's "streamed: final usage chunk" therefore becomes the lookup.
  - Same-request fallback after a 404 that carries `param` (if Task 10 / 11 find one): the next request moves on through
    cooling, as the spec's *my call* allows.
- **Calls made here.** The join is a remora-owned `x-request-id`, keyed by root id, provider and model. The body
  charge path (`send_back_raw_response`) is rejected. Floor scope uses `request_path_overrides`. Provider-wide
  cooling uses a `"*"` model row. The lookup budget is 4/s with a 1024 queue, and unpriced beyond it. The migration
  rebuilds `providers` and copies its keys first.
- **Open risks.** `/v1/requests` schema is undocumented (defensive parser plus smoke). The ZDR path composition is
  settled in Task 3 Step 1. A client-supplied `x-request-id` no longer reaches the engine log.
