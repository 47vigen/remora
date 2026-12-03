import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import type { Provider, StatsSummary } from "../../../../client/types.gen";
import { ProviderCards } from "./ProviderCards";

const items: Provider[] = [
  { name: "openrouter", kind: "builtin", type: "openrouter", key_count: 2, status: "ok" },
  { name: "local", kind: "openai-compatible", base_url: "http://h", key_count: 1, status: "down" },
  { name: "decide", kind: "typesafe-compatible", base_url: "https://d", key_count: 1, status: "unknown" },
  { name: "soniox", kind: "soniox", key_count: 1, status: "ok" },
  { name: "sp", kind: "surplus", min_discount: 30, balance_usd: 1.5, key_count: 1, status: "ok" },
  { name: "sp-new", kind: "surplus", min_discount: null, balance_usd: null, key_count: 1, status: "unknown" },
];
const subscriptions = [
  { provider: "codex", accounts: 3 },
  { provider: "kimi", accounts: 0 },
];

function setup(testing?: string, traffic?: Map<string, StatsSummary>) {
  const handlers = {
    onTest: vi.fn<(p: Provider) => void>(),
    onEdit: vi.fn<(p: Provider) => void>(),
    onDelete: vi.fn<(p: Provider) => void>(),
  };
  render(
    <ProviderCards items={items} subscriptions={subscriptions} traffic={traffic} testing={testing} {...handlers} />,
  );
  return handlers;
}

const card = (name: string) => screen.getByRole("article", { name });

test("one card per provider with its display group, and one per subscription provider with its account count", () => {
  setup();
  expect(within(card("openrouter")).getByText("API key")).toBeInTheDocument();
  expect(within(card("local")).getByText("API key")).toBeInTheDocument();
  expect(within(card("decide")).getByText("Decisions")).toBeInTheDocument();
  expect(within(card("soniox")).getByText("Speech-to-text")).toBeInTheDocument();
  const codex = card("Codex");
  expect(within(codex).getByText("3 accounts")).toBeInTheDocument();
  expect(within(codex).queryByRole("button", { name: /Actions/ })).toBeNull();
});

test("a card shows its target under the name and links to the provider", () => {
  setup();
  expect(card("openrouter")).toHaveTextContent("OpenRouter");
  expect(within(card("local")).getByText("http://h")).toBeInTheDocument();
  expect(within(card("local")).getByRole("link", { name: "local" })).toHaveAttribute("href", "/providers/local");
  expect(within(card("Codex")).getByRole("link", { name: "Codex" })).toHaveAttribute("href", "/providers/codex");
});

test("subscriptions without accounts sit apart, inviting a connection", () => {
  setup();
  expect(screen.getByText("Subscriptions to connect")).toBeInTheDocument();
  expect(within(card("Kimi")).getByText("Connect")).toBeInTheDocument();
});

const choose = async (name: string, action: string) => {
  await userEvent.click(within(card(name)).getByRole("button", { name: `Actions for ${name}` }));
  await userEvent.click(await screen.findByRole("menuitem", { name: action }));
};

test("the card menu tests, edits and deletes; the card being tested shows a pending menu", async () => {
  const h = setup("local");
  await choose("openrouter", "Test");
  expect(h.onTest).toHaveBeenCalledWith(items[0]);
  await choose("soniox", "Edit");
  expect(h.onEdit).toHaveBeenCalledWith(items[3]);
  await choose("decide", "Delete");
  expect(h.onDelete).toHaveBeenCalledWith(items[2]);
  expect(within(card("local")).getByRole("button", { name: "Actions for local" })).toHaveAttribute(
    "data-pending",
    "true",
  );
});

test("surplus cards show balance and discount floor", () => {
  setup();
  expect(within(card("sp")).getByText("$1.50 · 30 % off or better")).toBeInTheDocument();
  expect(within(card("sp-new")).getByText("Unknown · No floor")).toBeInTheDocument();
});

const makeSummary = (overrides: Partial<StatsSummary>): StatsSummary => ({
  requests: 0,
  errors: 0,
  error_rate: 0,
  latency_p50_ms: null,
  latency_p95_ms: null,
  prompt_tokens: 0,
  completion_tokens: 0,
  total_tokens: 0,
  cost_usd: 0,
  actual_cost_usd: 0,
  equivalent_cost_usd: 0,
  saving_usd: 0,
  fees_usd: 0,
  unpriced: { actual: 0, equivalent: 0 },
  ...overrides,
});

test("shows last-hour requests, error rate, and p95 on configured and connected subscription cards when present", () => {
  const traffic = new Map<string, StatsSummary>([
    ["openrouter", makeSummary({ requests: 1200, errors: 60, error_rate: 0.05, latency_p95_ms: 480 })],
    ["codex", makeSummary({ requests: 42, errors: 0, error_rate: 0, latency_p95_ms: 1500 })],
    ["local", makeSummary({ requests: 0, errors: 0, error_rate: 0, latency_p95_ms: null })],
  ]);
  setup(undefined, traffic);

  const orCard = card("openrouter");
  expect(within(orCard).getByText("1.2K req")).toBeInTheDocument();
  expect(within(orCard).getByText("5.0% err")).toBeInTheDocument();
  expect(within(orCard).getByText("p95 480ms")).toBeInTheDocument();

  const codexCard = card("Codex");
  expect(within(codexCard).getByText("42 req")).toBeInTheDocument();
  expect(within(codexCard).getByText("0.0% err")).toBeInTheDocument();
  expect(within(codexCard).getByText("p95 1.50s")).toBeInTheDocument();

  // No group (soniox) and zero-request group (local) show no traffic row.
  expect(within(card("soniox")).queryByText(/\breq\b/)).toBeNull();
  expect(within(card("local")).queryByText(/\breq\b/)).toBeNull();
  expect(within(card("Kimi")).queryByText(/\breq\b/)).toBeNull();
});
