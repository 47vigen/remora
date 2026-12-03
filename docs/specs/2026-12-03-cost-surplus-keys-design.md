# remora: true cost, a native Surplus provider, cost routing and key routing — design

Date: 2026-12-03. Status: accepted (the owner chose every feature; he delegated every implementation choice, and
those are marked *my call*). Research: Surplus API read live on 2026-12-03 (`/api/markets`, `/v1/models`,
`/api/markets/{model}`, `llms-full.txt`); engine behaviour read from `engines/bifrost` at 0.8.0.

## Intent

1. **True cost.** remora reports almost no cost today: a week of 630 M tokens shows under $8, because the engine
   prices a request only when the provider *name* is in its catalogue or the upstream returns `usage.cost`. Every
   request gets two numbers: **actual** (what was paid) and **equivalent** (what the same tokens cost at the model
   maker's list price). Their difference is the saving that subscriptions, free tiers and discount markets bring.
2. **A native Surplus provider.** [Surplus Intelligence](https://www.surplusintelligence.ai/markets) is an
   OpenAI-compatible market where sellers resell inference at a discount that changes all the time. It becomes a
   first-class provider kind: one key, its prices and health read from the market, its real charge read back, its
   balance shown, a discount floor that stops silent full-price billing.
3. **Cost routing.** A new alias strategy, `cost`: the members are models the owner judged equivalent; each request
   goes to the one that is cheapest right now, and a conversation stays on its model unless another is clearly
   cheaper.
4. **Key routing.** The six strategies, which today choose among aliases' members and subscription accounts, also
   choose among a provider's API keys.
5. **Stability.** The rest of the stability run that 0.8.0 cut short.

## Goals

- No silent `$0`: a request is priced, or shown as unpriced.
- Equivalent cost for every request whose model is in the catalogue, whatever the provider kind.
- Cost routing that never pays more than the cheapest equivalent member by more than the stickiness margin, and that
  degrades to `priority` when it has no prices.
- Every new behaviour testable against fakes; no test depends on a live upstream.

## Non-goals

- Quality, latency or uptime scoring in `cost` (the owner's alias membership is the quality decision).
- Routing between Surplus sellers (Surplus does that itself; remora chooses models, never sellers).
- A markets browser in the console (Surplus's site is that).
- Per-key budgets, rate limits, Prometheus, alerts, backup/restore, multi-user (a later, separate run).
- Billing per key (two billing modes on one upstream = two providers).
- A per-member discount floor (the engine sets request headers once per request, before its fallback chain; the floor
  lives on the provider, see §2).

## Anti-goals

- **A number that lies.** Unknown cost is "unpriced", never `0`. A list price is never shown as an actual charge.
- **Load on upstreams.** One markets read and one balance read per Surplus provider every 5 minutes; one catalogue
  read a day. No inference request is ever sent to measure anything.
- **A fork that drifts.** Engine changes are small, live on the fork branch, and get a row in `docs/patches.md`.
- **Heavy verification.** No test, gate or rehearsal copies or backs up a production database. Each task proves
  itself with unit tests on fakes and a focused e2e; Surplus gets one tiny real smoke call per release that touches
  it.

## Reversed from the 2026-10-16 spec

`docs/specs/2026-10-16-quota-routing-mcp-design.md` is amended with a dated note at each line:

- Non-goal "cost-, latency- or quota-scored strategies" (line 38): `cost` is added. It was ruled out for lack of
  price data; remora now has it.
- Non-goal "Session affinity at alias level" (lines 39–40): `cost` keeps a conversation on its member. Spreading
  strategies are unchanged.
- Anti-goal "no polling faster than five minutes" (line 47): kept. Every new poll runs at 5 minutes or slower.

## 1. True cost

### Two numbers per request

| billing | actual | equivalent |
|---|---|---|
| `metered` | the upstream's own charge (`usage.cost`, or a provider-specific source); else catalogue price × tokens, flagged `estimated` | catalogue price × tokens |
| `surplus` (kind) | the charge Surplus reports (§2); never the list price | Surplus's direct price for the model (`/v1/models` `pricing`) |
| `subscription` | `0` per request; the monthly fee appears at period level | catalogue price × tokens |
| `free` | `0` | catalogue price × tokens |

Tokens are priced by class: input, output, cache read, cache write (reasoning tokens bill as output). A request whose
model has no catalogue price has `equivalent = unpriced`; a metered request with neither an upstream charge nor a
price has `actual = unpriced`.

**Billing mode** is a per-provider setting with a default: subscription (OAuth) providers → `subscription`, kind
`surplus` → `surplus`, every other provider → `metered`. The owner overrides it (`free` for a free tier). A
subscription provider also has an optional **monthly fee** in USD.

**Period view.** For a range, a subscription provider's actual cost is its fee prorated over the days of the range
(*my call*: `fee × days / 30`). Per-request rows of that provider stay `0`. Equivalent minus actual is the saving.

### The price catalogue

- Source: `https://models.dev/api.json` (open data, per provider and model, input/output/cache prices in USD per
  1 M tokens), read once a day and kept in the store, so a restart or an outage keeps the last good copy.
  `REMORA_PRICES_URL` overrides it; empty turns the fetch off.
- **Lookup** (*my call*): the equivalent price is the model **maker's** price. A request's model id is normalized
  (lower case, `provider/` prefix and date suffix stripped, `.`/`-` unified) and looked up among the maker providers
  of the catalogue (anthropic, openai, google, xai, deepseek, mistral, moonshot, zhipu, qwen, meta …, ordered). A
  builtin provider is first looked up under its own type. Surplus models use Surplus's own direct price.
- **Override**: `price_as` on a provider-model pair names the catalogue entry to use (`provider/model`), for ids the
  normalizer cannot match.

### Where it is computed and kept

- The stats feed already reads every engine log row. For each row it computes both numbers once and writes them:
  - into the per-minute rollup (two new sums next to `cost_usd`, plus a count of unpriced requests);
  - into a per-request cost row in the store (kept as long as the raw log, 7 days), so the request log shows them;
  - into a per-day, per-provider-model-key rollup in the store, **kept forever** (the stats file is rebuildable; this
    table is not, so it lives in the migrated store).
- **Backfill** (*my call*): on first start of this release the feed re-reads the raw log it still has (7 days) and
  computes both numbers with today's prices, marked `estimated`.
- The engine's own `cost` stays available as one input (it is the upstream `usage.cost` when present) and is no
  longer shown as "cost".

### Metered upstream charges

- OpenRouter-style upstreams return `usage.cost` when asked. Remora asks for it on providers whose base URL is
  OpenRouter's (*my call*, the first task verifies the exact request flag with one call) so `actual` is the real
  charge.
- Other metered upstreams: catalogue price, `estimated`.

### Shown where

- Console overview, provider and alias pages, request log: actual, equivalent, saving; groupable by provider, alias,
  key, model; unpriced counted, never hidden.
- Settings → Billing: billing mode and monthly fee per provider; `price_as` overrides.
- MCP `remora_stats` and `remora_overview` return the same three numbers; `remora.yaml` carries billing, fee and
  overrides.

## 2. The Surplus provider

### Kind

`kind: surplus`. Base URL is fixed (`https://api.surplusintelligence.ai/v1`); only keys are needed. Options:

| option | effect |
|---|---|
| `min_discount` (0–100, default 0 = none) | requests go to `/min{N}/v1/…`; Surplus refuses with `404 minimum_discount_not_met` instead of billing above the floor. Not applied to embeddings (Surplus has no floor there). |
| `zdr` (default off) | zero-data-retention routing (`/zdr`). |

A different floor for some models = a second Surplus provider with the same key and its own floor. The existing
`openai-compatible` provider pointing at Surplus is migrated to this kind by configuration, not by code.

### The market snapshot

- A worker reads `GET /api/markets` (public, no key) every **5 minutes** while at least one Surplus provider exists
  (*my call*: the market's figures are precomputed every 15 minutes, so faster reads learn nothing), and
  `GET /v1/models` daily for direct prices and the model list.
- Kept in memory per model: best **trusted** input, output, cache-read, cache-write price (micro-USD per 1 M tokens;
  Surplus routes to trusted sellers only by default, so the market-wide best can be a price no request gets), healthy
  seller count, discount, discount trend, direct price. The last good snapshot survives a failed read; on boot the
  worker reads once before `cost` aliases use it.

### The real charge

- Non-streamed: `x-si-buyer-cost-micro` header / `usage.buyer_cost_micro` in the body.
- Streamed: the final usage chunk's `buyer_cost_micro` (remora already asks for usage on streams).
- Missing inline: `GET /v1/requests/{id}` with the upstream `x-request-id`, after the request ends, inside the
  endpoint's rate limit.
- Still unknown: `actual = unpriced`. The list price is never used as the actual.

### Errors

| upstream answer | remora |
|---|---|
| `404 minimum_discount_not_met`, `503 no_healthy_sellers`, `503 minimum_discount_supply_cooldown`, `503 no_healthy_trusted_sellers` | cool that member (provider/model) for the `Retry-After`, else 60 s |
| `402 insufficient_credit`, `402 budget_exceeded` | cool every member of that provider until the balance read shows credit (or 5 minutes) |

Fallback to the next alias member must happen on all of these. A Surplus 404 that carries `param` would stop the
engine's fallback chain; the second release verifies the body and, if so, the cooling above plus the `cost`
pre-filter are what move the next request on (*my call*).

### Balance

`GET /v1/payments/balance` (`credit_balance_usdc`, micro-USD, net of holds) on the same 5-minute schedule. Shown on
the Quota page beside subscription quota; the management API exposes it so an external health check can warn below
a threshold.

### Console and MCP

- Providers: a Surplus card with balance and floor.
- Alias editor: members of a Surplus provider are added from a searchable list of Surplus models.
- No new MCP tool; `remora_inspect` and `remora_alias_compile` show per-member market price for Surplus members.

## 3. The `cost` strategy

### Ranking

For each request on a `cost` alias:

1. Members of a Surplus provider with a snapshot are priced: `effective = in_share × input + out_share × output +
   cache_share × cache_read` with the alias's token mix. Members with zero healthy sellers, cooling or disabled are
   dropped from the ranking.
2. Priced members are ordered cheapest first; ties keep declared order.
3. Members that are not Surplus, or have no price, follow in declared order (they are the ordinary fallback).
4. No snapshot at all: the alias behaves as `priority`.

The first of the order is sent as the request's first member; the others are its fallbacks (the existing
header-selected rule mechanism of the spreading strategies).

### Token mix

Learned per alias from the last 7 days of its own traffic in the rollup (input, output, cache read). Under 50
requests of history: 3 input : 1 output, no cache (*my call*). The alias may pin a mix (`cost_mix`).

### Stickiness

- Session key: remora's existing affinity key (client `X-Session-ID` / `prompt_cache_key`, else a hash of the client
  key and the first user message).
- A session keeps its member while the member is live and no other member is at least **20 %** cheaper. In memory
  only, idle expiry 1 hour; a restart costs one cache miss per session.

### Shown where

Alias page and `remora_inspect` / `remora_alias_compile`: per member, effective price, discount, trend, healthy
sellers, and which member a new session would get now and why.

## 4. Key routing

- A provider with several keys chooses among them with the same six names: `priority`, `fill-first`, `round-robin`,
  `random`, `p2c`, `least-used`; keys get an optional priority number.
- Default `random`: exactly today's behaviour (uniform weighted-random selection), so nothing changes until set.
- Within one request, a key that fails for a key-specific reason (401/403, 402, quota) is skipped and the next key
  tried. **401 disables the key** until edited or re-enabled. Repeated 429 cools that key, not the member.
- Stats, logs and the console show per-key traffic, errors and last use.
- The engine work (selector, per-key cooldown filter, 401 handling) is a patch on the front-door fork. Its exact
  shape is decided against the fork's key selector and key-pool hooks in the plan, recorded in `docs/patches.md`.

## 5. Stability

- Find and fix the cause of the multi-second delay between a cooling decision and its effect on ARM64 (the e2e
  window was only widened).
- `GET /api/logs?provider=<subscription provider>` without a status filter times out after 10 s: make it bounded.
- A periodic health probe for each engine after boot (today only the boot wait probes).
- Small fixes from the 2026-11-02 code review: engine key redaction beyond `sk-bf-…` (L4), `X-Forwarded-Proto`
  trust (L5), stats by key return names (L6), `/api/system/version` behind auth (L7a).
- Console items on screens this run changes: alias member health and traffic, provider cards with traffic and model
  list, key last use.
- A soak on the owner's instance after release.

## Shared contracts

Every plan uses these names. A plan that needs more defines it in its own Interfaces block.

### Releases and order

| # | release | plan | migration |
|---|---|---|---|
| 1 | true cost | `docs/plans/2026-12-03-14-true-cost.md` | `0014_cost.sql` |
| 2 | Surplus provider | `docs/plans/2026-12-03-15-surplus-provider.md` | `0015_surplus.sql` |
| 3 | `cost` strategy | `docs/plans/2026-12-03-16-cost-strategy.md` | `0016_cost_strategy.sql` |
| 4 | key routing | `docs/plans/2026-12-03-17-key-routing.md` | `0017_key_routing.sql` |
| 5 | stability | `docs/plans/2026-12-03-18-stability.md` | `0018_*` only if needed |

Strictly in order: each branches from `main` after the previous merged. One PR per release.

### Store (names fixed; column details belong to the plan)

- `0014`: `provider_billing(provider PK, mode, monthly_fee_usd NULL)` (covers API and subscription providers);
  `price_catalog(source, model, input, output, cache_read, cache_write, fetched_at)`;
  `price_override(provider, model, price_as, PK(provider, model))`; `request_cost(log_id PK, at, provider, model,
  key_id, actual_usd NULL, equivalent_usd NULL, actual_state, equivalent_state)`; `cost_daily(day, provider, model,
  key_id, requests, actual_usd, equivalent_usd, unpriced_actual, unpriced_equivalent, PK(day, provider, model,
  key_id))`.
- `0015`: provider columns `min_discount INTEGER NULL`, `zdr INTEGER NOT NULL DEFAULT 0`; kind `surplus` accepted.
- `0016`: alias column `cost_mix TEXT NULL` (JSON `{in, out, cache}`); strategy `cost` accepted.
- `0017`: provider column `key_strategy TEXT NOT NULL DEFAULT 'random'`; key columns `priority INTEGER NULL`,
  `disabled_reason TEXT NULL`.
- States: `actual_state`, `equivalent_state` ∈ `exact`, `estimated`, `unpriced`.

### Configuration (`remora.yaml`)

```yaml
providers:
  - name: surplus
    kind: surplus
    min_discount: 30
    zdr: false
    billing: surplus          # default by kind; metered | subscription | free | surplus
    key_strategy: random      # six names
    keys: [{name: main, value: env:SURPLUS_KEY, priority: 1}]
billing:                      # subscription providers and overrides
  - provider: codex
    mode: subscription
    monthly_fee_usd: 100
price_as:
  - {provider: some-provider, model: some-model, price_as: openai/gpt-x}
aliases:
  - name: cheap-smart
    strategy: cost
    cost_mix: {in: 0.7, out: 0.1, cache: 0.2}   # optional
    members: [surplus/glm-5.3, surplus/deepseek-v4-flash, other/model]
```

### Runtime

| name | default | meaning |
|---|---|---|
| `REMORA_PRICES_URL` | `https://models.dev/api.json` | catalogue source; empty = off |
| `REMORA_PRICES_INTERVAL` | `24h` | catalogue refresh |
| `REMORA_SURPLUS_INTERVAL` | `5m` | market and balance refresh; refused below `5m` |

### API (shapes belong to the plans; names fixed)

- Stats and logs gain `actual_cost_usd`, `equivalent_cost_usd`, `saving_usd`, `unpriced` (the old `cost_usd`
  remains, deprecated, equal to `actual_cost_usd`).
- `GET/PUT /api/billing`, `GET/PUT /api/price-overrides`.
- `GET /api/providers/{name}/market` (Surplus snapshot for its models), `GET /api/providers/{name}/models`.
- `GET /api/quota` gains a `balances` section.

### Verification rule (every plan, every task)

Unit tests on fakes and the e2e harness with the fakes image; a fake Surplus (markets, models, balance, requests,
inline costs, every error above) in `test/fakes`. `go test -race ./...`, `golangci-lint run`, and for `web/` or
`api/openapi.yaml` changes the web gen/typecheck/lint/test. No production data, dump or backup is copied, restored or
tested against. The real Surplus smoke calls (a few tokens) are run by the owner at deploy time, never in CI or by
the builder.

### Settled while planning

Each plan records its evidence; these refine the sections above and win over them:

- OpenRouter returns `usage.cost` on every response; no request flag is added (plan 14).
- `cost_daily` is keyed by provider/model/key, so cost by alias or client key exists only in the rollup's window
  (plan 14).
- `usage.buyer_cost_micro` never passes the engine; streamed Surplus charges come from `GET /v1/requests/{id}`,
  joined on a remora-generated `x-request-id` (plan 15).
- Alias traffic must count member rules, not only the default rule; plan 16 publishes the rule → alias map.
- Key 401/429 handling is remora-side from the engine's per-attempt log; 403 cools a key but does not disable it
  (plan 17).
- Stability: H2, L4 (logs), L5, L6 and L7a are already satisfied at 0.8.0 (plan 18 has the evidence).
- An "Interfaces consumed" block in a plan is an assumption made before the previous release existed. The merged
  code of the previous release wins; the builder adapts the plan to it.

### Process

Branch per release, Conventional Commits, PR to `main`, one review round, release-please versions. Before a release
with a migration is deployed, the store file alone is copied aside (seconds); the engine log database is not.

## Left to the builder

- The exact OpenRouter request flag for `usage.cost`.
- Whether Surplus's 404 body carries `param`.
- How the per-request Surplus charge is joined to the engine log row (response hook + upstream request id, or
  another key the engine exposes).
- The models.dev maker list and normalizer table, with tests for the ids in use.
- The engine hooks for key routing, against the fork at the pinned version.
