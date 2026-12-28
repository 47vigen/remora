# remora

An open-source LLM gateway that rides on well-maintained engines instead of rebuilding them, and gives them one
API, one UI and one configuration.

## What it does

- One OpenAI-compatible endpoint for chat, responses, messages, embeddings, speech-to-text and decision models.
- Subscription accounts (Antigravity, Codex, Grok and more) next to API-key providers, pooled.
- Aliases with nested fallback chains: free and subscription capacity first, paid providers when a member answers
  429 or 402.
- Keys per consumer, with allowlists on aliases, usage and logs.
- A small web UI, a management API, and `remora.yaml` import/export.
- One image, one port, one volume.

## Quick start

You need Docker, `curl`, `jq` and `openssl`. CI runs the shell blocks of this section, in order, on every pull
request and before every release, so they work as written.

<!-- quickstart:begin -->

Start remora with an admin password you choose, and wait until it is healthy. The first boot can take up to two
minutes on a slow host.

```sh
export REMORA_ADMIN_PASSWORD="$(openssl rand -hex 16)"
docker run -d --name remora -p 8080:8080 -v remora-data:/data -e REMORA_ADMIN_PASSWORD ghcr.io/47vigen/remora:latest
for _ in $(seq 60); do curl -fsS http://localhost:8080/healthz >/dev/null 2>&1 && break; sleep 2; done
curl -fsS http://localhost:8080/healthz
```

Open <http://localhost:8080> and sign in with that password (`echo "$REMORA_ADMIN_PASSWORD"` shows it). Then:

1. **Providers → Add**: an OpenRouter provider with your OpenRouter key.
2. Optionally, **Providers → a subscription provider → Add account**: sign in with the provider in your browser,
   then paste the final address back into remora. Read
   [Subscription accounts and terms of service](#subscription-accounts-and-terms-of-service) first.
3. **Keys → Create**: a key for your client. Its value is shown once; copy it then.

The same from a shell, with the [management API](api/openapi.yaml): sign in (the session cookie goes to a
temporary file, removed at the end), add the provider, and create a key that may call any OpenRouter model.

```sh
export UPSTREAM_URL=https://openrouter.ai/api UPSTREAM_KEY=sk-or-your-key
COOKIES="$(mktemp)"
jq -n --arg password "$REMORA_ADMIN_PASSWORD" '{password: $password}' |
  curl -fsS -c "$COOKIES" -H 'Content-Type: application/json' -d @- http://localhost:8080/api/auth/login
jq -n --arg url "$UPSTREAM_URL" --arg key "$UPSTREAM_KEY" \
  '{name: "openrouter", kind: "builtin", type: "openrouter", base_url: $url, keys: [{name: "main", value: $key}]}' |
  curl -fsS -b "$COOKIES" -H 'Content-Type: application/json' -d @- http://localhost:8080/api/providers >/dev/null
REMORA_KEY="$(curl -fsS -b "$COOKIES" -H 'Content-Type: application/json' \
  -d '{"name":"my-app","allow":["openrouter/*"]}' http://localhost:8080/api/keys | jq -r .value)"
export REMORA_KEY
rm -f "$COOKIES"
```

Call a model with the new key. Models are named `provider/model`. The engines load a new provider within a few
seconds, so the call is retried a few times.

```sh
curl -fsS --retry 10 --retry-delay 2 --retry-all-errors http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $REMORA_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"openrouter/openai/gpt-4o-mini","messages":[{"role":"user","content":"Say hi"}]}' |
  jq -r '.choices[0].message.content'
```

<!-- quickstart:end -->

To run remora with Docker Compose instead, use [`deploy/compose.yaml`](deploy/compose.yaml).

## Configuration

remora reads its settings from the environment. Everything else (providers, accounts, aliases, keys) lives in its
store and is managed in the UI, through the management API, or with `remora.yaml`.

| Variable | Default | What it does |
|---|---|---|
| `REMORA_LISTEN` | `:8080`, in the image `127.0.0.1:8081` | The address of remora's listener: `/v1`, `/api`, `/mcp` and `/healthz`. In the image, nginx owns port 8080, serves the UI and proxies those paths here. |
| `REMORA_TRUSTED_PROXIES` | `127.0.0.0/8,::1` | IP addresses or CIDR ranges the image's nginx trusts for forwarded client IP and scheme, separated by commas or spaces; set to an empty string to trust none. When an external reverse proxy reaches the container over a Docker bridge or LAN, add that proxy's CIDR here so client IPs and rate limiting stay accurate. |
| `REMORA_DRAIN_TIMEOUT` | `5s` | Maximum time for in-flight requests to finish after shutdown starts. A positive duration such as `30s` or `5m`. New `/v1` requests receive `503` with `Retry-After` during the drain. |
| `REMORA_DATA` | `/data` | The data directory. Mount a volume here. |
| `REMORA_ADMIN_PASSWORD` | unset | The admin password, used only while no admin exists. After the first boot the stored password wins; change it in Settings. When unset at first boot, a password is generated and written to the log once. |
| `REMORA_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `REMORA_ENGINE_DIR` | `/usr/local/lib/remora/engines` | Where the engine binaries are. The image sets this up; change it only for a custom build. |
| `REMORA_MASTER_KEY` | unset | The key that encrypts stored provider keys: base64, 32 bytes. When unset, `$REMORA_DATA/master.key` is generated at first boot. Back it up with the volume: without it, stored provider keys cannot be decrypted. |
| `REMORA_PORT_ROUTER` | `18080` | The loopback port of the routing engine. |
| `REMORA_PORT_ACCOUNTS` | `18317` | The loopback port of the subscription engine. |
| `REMORA_PORT_SPEECH` | `18090` | The loopback port of the speech-to-text adapter. |
| `REMORA_SONIOX_BASE_URL` | `https://api.soniox.com` | The Soniox API the speech-to-text adapter calls. |
| `REMORA_SONIOX_POLL_INTERVAL` | `1s` | How often the adapter polls a running Soniox transcription. |
| `REMORA_SONIOX_DEADLINE` | `30m` | How long the adapter waits for one transcription before it gives up. |
| `REMORA_SONIOX_SWEEP_INTERVAL` | `10m` | How often the adapter deletes leftover Soniox files and transcriptions. |
| `REMORA_COOLING_429_COUNT` | `3` | How many 429 answers within the window cool an alias member. |
| `REMORA_COOLING_429_WINDOW` | `60s` | The window for `REMORA_COOLING_429_COUNT`. |
| `REMORA_COOLING_DEFAULT` | `5m` | How long a member cools when the upstream gave no retry hint. |
| `REMORA_COOLING_POLL` | `1s` | How often the shared cooling and stats feed reads the request log. |
| `REMORA_STATS_BACKFILL_PACE` | `500ms` | Positive delay between historical request-log pages while catching up the stats database. |
| `REMORA_COOLING_SUBSCRIPTION_DEFAULT` | `30s` | How long a subscription account member cools when the upstream gave no retry hint. A retry hint always wins. |
| `REMORA_CHAIN_HEADER_TIMEOUT` | `300s` | Maximum time to wait for response headers on a multi-member fallback chain or a subscription member (`0` disables the cap). Transcriptions stay uncapped. |
| `REMORA_STREAM_EARLY_HEADERS` | `60s` | For streaming requests (`stream: true`), send `200 text/event-stream` headers and `: keep-alive` comments after this wait so a reverse proxy keeps the connection open while upstream thinks (`0` disables). |
| `REMORA_QUOTA_INTERVAL` | `15m` | How often each subscription account's quota is checked. At least `5m`; `0` turns background checks off, and the Refresh buttons still work. |
| `REMORA_PRICES_URL` | `https://models.dev/api.json` | The model price catalogue URL. Set to an empty string to turn catalogue fetches off and keep any stored copy only. |
| `REMORA_PRICES_INTERVAL` | `24h` | How often the model price catalogue is refreshed. At least `1h`. |
| `REMORA_SURPLUS_INTERVAL` | `5m` | How often Surplus market prices and balances are refreshed. At least `5m`. |
| `REMORA_TEST_SURPLUS_BASE_URL` | unset | Test-only override for the Surplus API base URL. |
| `REMORA_LOG_CONTENT` | `false` | Keep request and response bodies in the request log. Off by default: the log keeps metadata and errors only. |
| `REMORA_LOG_RETENTION_DAYS` | `7` | Days to keep raw request logs (at least `1`). Stats rollups keep at least `8` days (`max(8, retention + 1)`). |
| `REMORA_PPROF_ADDR` | unset | A loopback `host:port`, such as `127.0.0.1:6060`, that serves Go profiling (`net/http/pprof`) on its own listener. Off when unset; any other host is refused. |

Behind a reverse proxy, add the proxy hops you control (such as a Docker bridge or LAN CIDR when the proxy reaches the container over the network) to `REMORA_TRUSTED_PROXIES` so client IPs and rate limiting stay accurate, append the actual peer address to `X-Forwarded-For` at each hop, and set `X-Forwarded-Proto` at the TLS terminator. Behind Cloudflare or another proxy with a 100 s read timeout, streaming requests stay open past 100 s through `REMORA_STREAM_EARLY_HEADERS`, while non-streaming answers that take longer than 100 s need a direct or non-Cloudflare base URL.

When changing `REMORA_DRAIN_TIMEOUT`, set Compose `stop_grace_period` (or `docker stop -t` in seconds) to at least
the drain timeout plus 5 seconds. remora allows 3 extra seconds for its own shutdown; the remaining time lets nginx
finish gracefully. While nginx is still listening after the remora listener closes, nginx returns `503` with
`Retry-After: 1` instead of `502`. The same fallback applies to nginx-generated `502` responses outside shutdown;
HTTP errors returned by remora itself pass through unchanged.

The internal ports are bound to `127.0.0.1` inside the container and are never published. Change them only when
they collide with something else in the container.

The `remora export`, `remora apply` and `remora import` commands talk to a running remora:

| Variable | Default | What it does |
|---|---|---|
| `REMORA_URL` | `http://127.0.0.1` on the port of `REMORA_LISTEN` | The remora to talk to. |
| `REMORA_TOKEN` | unset | An API token (Settings → API tokens). Without one, `REMORA_ADMIN_PASSWORD` signs in. |
| `REMORA_PROVIDER_<PROVIDER>_<KEY>` | none | A provider key's value. `remora.yaml` never holds secrets, only `env:` references with these names; `apply` reads them from the environment. |
| `REMORA_KEY_<NAME>` | none | A client key's value, the same way. |

In the last two names, letters are upper-cased and every other character that is not a letter or digit becomes
`_`: the key `main` of provider `openrouter` is `REMORA_PROVIDER_OPENROUTER_MAIN`.

### The data directory

```
/data/remora.db     remora's store (SQLite), the source of truth
/data/master.key    the generated master key, when REMORA_MASTER_KEY is unset
/data/<engine>/     one directory per engine: its configuration, request logs and subscription account credentials
```

**The data volume is the secret.** Remora seals engine credentials in `remora.db`, but the volume can also
contain `master.key`, an engine configuration with its own encryption key, and OAuth credential files. Restrict
access to the volume and encrypt its backups. Keep the master key separate from the volume backup: if you use
`master.key`, back it up separately; for new installations, supply `REMORA_MASTER_KEY` from a separate secret
store to avoid writing the key to the volume. You need that same key to restore `remora.db`.

### Memory

Set a container memory limit of at least **1.5 GiB**; **2 GiB** gives more headroom. The
[Compose example](deploy/compose.yaml) shows how to set it. When remora detects a finite cgroup v2
memory limit, it uses 50% of the limit for the routing engine's `GOMEMLIMIT`, 15% for the
subscription engine's, and 10% for its own. The remaining 25% leaves room for SQLite caches and
other memory outside the Go runtimes. Without a detected limit, remora does not set these targets
automatically. `GOMEMLIMIT` is a soft target for Go's garbage collector, not a hard cap on process memory.

The routing engine's SQLite request log uses a page cache of up to about 40 MiB per database
connection (10,000 pages at the usual 4 KiB page size). As more requests are logged, the database
grows on disk; the page cache does not grow with the size of the stored history.

## Architecture

```
                         one port (default 8080), nginx in front
client ──► remora ──┬── /v1/*  inference proxy ──► routing engine (127.0.0.1) ──┬── API-key providers (OpenRouter, ...)
                    │                              see Credits                  ├── subscription engine (127.0.0.1) ──► Antigravity, Codex, Grok, ...
                    │                                                           │   see Credits
                    │                                                           └── speech-to-text adapter (127.0.0.1, inside remora) ──► Soniox
                    ├── /api/*  management API (OpenAPI)
                    └── /       web UI (static files, brotli and gzip built ahead)
```

remora is one image with one exposed port. Inside it, remora supervises the engines as child processes bound to
loopback ports, writes their configuration from its own store, and restarts them when they crash. Clients and
admins only ever talk to remora: one key format, one error format, one API, one UI.

## Subscription accounts and terms of service

Using consumer subscriptions through a proxy may conflict with the terms of service of the companies that offer
them. Read those terms and decide for yourself; remora does not change them.

## Account quota

The **Quota** page shows, for every Antigravity, Codex and Claude account, how much of each quota window is left and
when it resets. Other subscription providers show their status and cooldowns only. remora checks one account at a
time, at least 2 seconds apart, through each account's own proxy, and never by sending a prompt. Codex and Claude
accounts that served traffic recently reuse the quota headers of that traffic instead of being checked. At the
default `REMORA_QUOTA_INTERVAL`, about 20 Antigravity accounts cost about 80 upstream calls an hour. "Unknown" means
the provider did not report that number. A manual refresh of one account runs at most once a minute.

## Dropped parameters

When a Codex member (`x-remora-served-by` starts with `codex/`) serves a request, the
`x-remora-dropped-params` response header lists known dropped or overridden top-level parameters, sorted and
comma-separated. A token limit translated to `max_output_tokens` is not considered dropped. The header is absent
when nothing is reported or another provider served the request. It works for streaming and non-streaming answers,
but not on the Responses WebSocket route.

- **`/v1/chat/completions`**: every key except `model`, `messages`, `stream`, `stream_options`,
  `reasoning_effort`, `response_format`, `text`, `tool_choice`, `tools`, `service_tier`, `parallel_tool_calls`, and
  the first numeric limit in this order: `max_completion_tokens`, `max_tokens`, `max_output_tokens`. Also
  `service_tier` unless it is `priority`, `fast` or `ultrafast` (any case), and `parallel_tool_calls` unless it
  is `true` or `false`.
- **`/v1/responses`**: `temperature`, `top_p`, `truncation`, `prompt_cache_options`, `prompt_cache_retention`,
  `user` and `context_management`; the same rules for `service_tier` and `parallel_tool_calls`; and `store` unless
  it is `false`. A non-null `max_output_tokens` takes precedence over both legacy limits. If absent or null, the
  first numeric limit among `max_completion_tokens` and `max_tokens` is used. Unused legacy limits and a null
  `max_output_tokens` replaced by a fallback are reported.
- **`/v1/messages`**: `temperature`, `top_p` and any `max_tokens` that is not a positive integer.
- Any other endpoint: nothing.

The list is checked against the engine on every engine update by contract tests. What remora does and does not do,
each row with the test that proves it, is in [`docs/parity.md`](docs/parity.md).

## Thinking level

A subscription model in an alias may carry an explicit thinking level as a suffix: `(minimal)`, `(low)`,
`(medium)`, `(high)`, or a token budget such as `(1024)`, where `(0)` turns thinking off. For example, an alias
`flash-fast` with the member `antigravity/gemini-3-flash(low)` answers faster than one without the suffix.

- The suffix applies only to subscription models; the alias API refuses it on any other provider.
- For that member it overrides the client's `reasoning_effort`. A model without thinking ignores it.
- No existing alias changes, and there is no default level: a faster tier is a separate, named alias.

## Routing strategies

Six strategies decide which member of an alias, and which account of a subscription provider, a request tries
first; aliases add a seventh, `cost`. "Live" means not cooling and not disabled. "Busy" means requests started in the
last 60 seconds, counted in memory (a restart resets it). Ties go to the declared order.

| strategy | first pick | fallback after the first pick |
|---|---|---|
| `priority` | the first live member in order / the highest priority tier, rotating inside it | the rest, in order |
| `fill-first` | the first live member in order, staying on it until it cools | the rest, in order |
| `round-robin` | a rotation with one cursor per alias / per provider | the other live members, rotated from the pick |
| `random` | uniform over the live members | the other live members, rotated from the pick |
| `p2c` | two distinct live members at random; the less busy one wins | the other live members, rotated from the pick |
| `least-used` | the least busy live member | the other live members, rotated from the pick |
| `cost` | the cheapest live member at the alias's token mix (Surplus members by market price; other members after, in order) | the rest in that order |

- **Aliases.** Set `strategy` on the alias (form, API or `remora.yaml`); omitted means `priority`. For an alias,
  `priority` and `fill-first` behave the same: cooling already moves a request past a member that stopped answering.
  A WebSocket session on `/v1/responses` always uses the declared order (or for `cost`, the cost order of the last
  compile without stickiness), because its headers are fixed before any model is known. With a spreading strategy, the
  turns of one conversation may land on different members.
- **Cost routing (`cost`, alias-only).** Surplus members are priced at the alias's 7-day learned token mix (defaulting
  to 3 input : 1 output under 50 requests, or pinned via `cost_mix`), and non-Surplus or unpriced members follow in
  declared order; without market prices, `cost` behaves as `priority`. A conversation keeps its member on the
  affinity key until another live member is at least 10 % cheaper, with 1-hour idle expiry in memory only (a restart
  costs one cache miss per session). A Surplus floor refusal (`404 minimum_discount_not_met`) carries no `param`, so
  it falls back in-request and cools the member for `Retry-After` or 60 s; members with zero healthy sellers are
  pre-filtered out of the ranking.
- **Time per member (`attempt_timeout_seconds`, off by default).** A member that accepts a request and then stays silent
  is not an error, so nothing falls back until the whole request dies. With this set, every member but the last has that
  many seconds for its first output: the first token of a stream, or the whole answer of any other request. Then the next
  member runs. Choose it above the time a normal full answer takes, and keep the sum over the members under
  `REMORA_CHAIN_HEADER_TIMEOUT`. A member that answers in time on fewer than half of its last 20 attempts (10 minutes, at
  least 5) leaves the chain of the aliases that set that time; each time is judged on its own. It gets one real request again after a minute, then after
  twice as long up to 10 minutes, with the live members behind it, and returns on the first answer in time, or when no request carried its retry for 10 minutes (a
  WebSocket session does not). The provider
  may still bill an attempt that was cut off. The alias a client calls decides; a nested alias's own value is not used.
- **Accounts.** Each subscription provider has one strategy, default `round-robin`, set on its page in the console,
  through `PUT /api/accounts/strategies/{provider}`, or in `remora.yaml` as `account_strategies: {codex: p2c}`. Each
  account has a priority number, default 0, editable on the same page: `priority` honours the numbers and takes turns
  inside equal ones; `fill-first` uses one account at a time, highest priority first, then the oldest account. The
  other four treat every account alike. A conversation that already has an account keeps it while that account is
  live; the strategy decides first turns and moves.
- **Upgrading.** Aliases stored with `round-robin` before this version picked a member at random; they were migrated
  to `random`, which keeps that behaviour. `round-robin` now rotates.

## Key routing

An API-key provider with multiple keys selects among its **live** keys using `key_strategy` (default `random`), set
on the provider in the console, through the management API, or in `remora.yaml`. A key is **live** when it is enabled,
has no disabled reason, and is not cooling. Each key takes an optional non-negative `priority` number; `priority` and
`fill-first` honour it, while the other four strategies treat every key alike. "Busy" means requests started on a key
in the last 60 seconds, counted in memory (a restart resets it).

| strategy | how a key is chosen |
|---|---|
| `priority` | Highest priority first; equal priorities take turns. |
| `fill-first` | One key at a time: highest priority, then by name. |
| `round-robin` | Keys take turns. |
| `random` | A random key (the default). |
| `p2c` | Two random keys; the less busy one serves. |
| `least-used` | The least busy key. |

- **Ties and sessions.** Under `fill-first`, ties go to the key name. A request carrying a session header stays on its
  bound key while that key is live; the strategy decides first turns and rebinds. WebSocket and realtime routes always
  use `random`.
- **Per-key failures and disabling.** When a key fails for a reason of its own (such as 401, 403, or quota), another
  live key finishes the same request when possible. A `401` disables the key until its value is edited or it is
  re-enabled (in the console or via `POST /api/providers/{name}/keys/{key}/enable`).
- **Key cooling.** A `403`, a quota failure, or a `429` with a wait (`Retry-After`) cools the key at once (for that
  wait, or `REMORA_COOLING_DEFAULT`). Repeated `429` answers without a wait cool the key after
  `REMORA_COOLING_429_COUNT` hits within `REMORA_COOLING_429_WINDOW` for `REMORA_COOLING_DEFAULT`. A provider's last
  live key is never cooled; its failure goes to its alias member instead. Key cooldowns live in memory only and reset
  on restart.

## MCP

remora serves its management tools over the Model Context Protocol, so Claude Code or any MCP client can operate it:
at `/mcp` on the same listener (stateless Streamable HTTP), and over stdio with `remora mcp`. Every tool calls the
management API, with the same authentication, validation and errors.

The only credential is an API token from Settings → API tokens, sent as `Authorization: Bearer`. The console's
session cookie is not accepted on `/mcp`.

```sh
claude mcp add --transport http remora https://<host>/mcp --header "Authorization: Bearer rmt_..."
claude mcp add --transport stdio --env REMORA_URL=https://<host> --env REMORA_TOKEN=rmt_... remora -- remora mcp
```

| tool | kind | covers |
|---|---|---|
| `remora_overview` | read | health, version, counts, accounts out of the pool, cooling, quota per provider |
| `remora_inspect` | read | list or show providers, accounts, aliases (with the compiled chain), keys (with usage), API tokens, cooling, quota, account strategies, logins |
| `remora_logs` | read | search the request log, or one entry; bodies cut to 4096 bytes |
| `remora_stats` | read | totals over a range, grouped by key, alias, provider or model |
| `remora_alias_compile` | read | preview the chain an alias definition compiles to |
| `remora_provider_test` | read | test one provider; sends one real request |
| `remora_config_export` | read | the current `remora.yaml` |
| `remora_config_plan` | read | the changes a whole or partial `remora.yaml` would make, and its `plan_hash` |
| `remora_config_apply` | write, destructive | apply a planned document; refuses with the fresh plan if the configuration changed since |
| `remora_delete` | write, destructive | delete a provider, alias, client key or account |
| `remora_account` | write | enable, disable, set priority, reset cooldown, refresh quota, sign in, import a credential |

Providers, aliases, keys and both strategy kinds change only through plan then apply. `prune` is off by default
here, so a partial document adds or updates exactly what it names and deletes nothing; a full replace says
`prune: true`, and its delete rows are what you confirm. Claude Code's permission rules match
`mcp__remora__<tool>`, so the read tools can be allowed and the writes kept on ask.

## Verifying an image

Every release image is signed with cosign (keyless, by the release workflow) and carries an SBOM and build
provenance. Verify a digest with:

```sh
cosign verify ghcr.io/47vigen/remora@<digest> \
  --certificate-identity-regexp '^https://github\.com/47vigen/remora/\.github/workflows/release\.yml@refs/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

## Documentation

The design, the plans, the research and the maintainer notes are indexed in [`docs/README.md`](docs/README.md).

## Credits

remora composes two engines, and never forks them for long:

- [Bifrost](https://github.com/maximhq/bifrost) by Maxim AI (Apache-2.0) is the routing engine: inference routing
  and same-request fallback across providers, API-key providers, embeddings, transcription transport, decision
  models, and the request logs and analytics behind remora's logs and stats.
- [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (MIT) is the subscription engine: OAuth sign-in for
  subscription accounts, account pooling, token refresh, and per-account cooldown and quota.

Their licenses and notices are in [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md). Every change remora carries
on top of an engine, with its upstream pull request, is in [`docs/patches.md`](docs/patches.md).

## License

[Apache-2.0](LICENSE).
