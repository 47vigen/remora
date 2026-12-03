# OpenRouter usage accounting (`usage.cost`)

Date: 2026-12-03. Source: [OpenRouter Usage Accounting](https://openrouter.ai/docs/use-cases/usage-accounting) (public
documentation and API reference for Chat Completions and Responses APIs; no API calls were sent). Engine lines checked
against `engines/bifrost` (`transports/v2.6.0`).

## Upstream behaviour

- **Included by default.** Detailed usage accounting, including `usage.cost`, is automatically returned on every
  response for both the Chat Completions and Responses APIs, in both non-streaming and streaming modes.
- **Unit.** `usage.cost` is reported in USD credits.
- **Request flags deprecated.** `usage: { include: true }` and `stream_options: { include_usage: true }` are deprecated
  and have no effect.
- **Streaming.** On streaming responses, cumulative usage and `usage.cost` appear in the final SSE chunk (the
  `response.completed` event in the Responses API, or the terminal data chunk in Chat Completions).

## Engine path in Bifrost

1. `engines/bifrost/core/schemas/chatcompletions.go:2814-2820` (`BifrostCost.UnmarshalJSON`): unmarshals a bare float
   from `usage.cost` directly into `bc.TotalCost`.
2. `engines/bifrost/framework/modelcatalog/datasheet/cost.go:565-571`: when `input.usage != nil` and
   `s.providerCostUsable(input.usage.Cost, routingInfo.Provider)` is true (and similarly `input.imageUsage` for image
   responses), the datasheet pricing path returns `input.usage.Cost` directly instead of computing a list-price
   estimate.

## Decision

**No request flag is added.**

Remora sets `X-Bf-Passthrough-Extra-Params: true` on upstream requests (`internal/proxy/proxy.go:26,454`), forwarding
unknown JSON body parameters through to the front door. Any body flag injected by remora would therefore be sent to
every member of a fallback chain, not only OpenRouter-style providers. Since OpenRouter already includes `usage.cost`
by default and the opt-in flags are deprecated, remora leaves request bodies unmodified.
