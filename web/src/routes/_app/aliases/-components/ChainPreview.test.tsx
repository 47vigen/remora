import { render, screen, within } from "@testing-library/react";

import { ChainPreview } from "./ChainPreview";

test("draws the chain in order, the first model not cooling as serving, nested aliases under their name", () => {
  render(
    <ChainPreview
      isLoading={false}
      targets={2}
      nodes={[
        { ref: "cp/y", depth: 0, kind: "model", position: 1, coolingUntil: "2026-10-14T10:30:00Z" },
        { ref: "free", depth: 0, kind: "alias" },
        { ref: "or/x", depth: 1, kind: "model", position: 2, serving: true },
        { ref: "ghost", depth: 0, kind: "alias", problem: "unknown" },
      ]}
    />,
  );
  expect(screen.getByRole("heading", { name: "Fallback chain" })).toBeInTheDocument();
  const items = within(screen.getByRole("list")).getAllByRole("listitem");
  expect(items).toHaveLength(4);
  expect(items[0]).toHaveTextContent("1");
  expect(items[0]).toHaveTextContent("cp/y");
  expect(items[0]).toHaveTextContent("Cooling");
  expect(items[0]).not.toHaveTextContent("Serving");
  expect(items[1]).toHaveTextContent("free");
  expect(items[1]).toHaveTextContent("Alias");
  expect(items[2]).toHaveTextContent("or/x");
  expect(items[2]).toHaveTextContent("Serving");
  expect(items[2]).toHaveClass("pl-5");
  expect(items[3]).toHaveTextContent("Unresolved");
  expect(screen.getByText("Compiles to 2 targets")).toBeInTheDocument();
});

test("a compile error is shown as an alert", () => {
  render(<ChainPreview isLoading={false} nodes={[]} error="Alias “a” has a cycle: a → b → a" />);
  expect(screen.getByRole("alert")).toHaveTextContent("Alias “a” has a cycle: a → b → a");
});

test("an empty draft explains what the preview shows", () => {
  render(<ChainPreview isLoading={false} nodes={[]} />);
  expect(screen.getByText("Name the alias and add members to see the targets it tries, in order.")).toBeInTheDocument();
});

test("shows effective input/output price and healthy sellers for a market target", () => {
  render(
    <ChainPreview
      isLoading={false}
      targets={1}
      nodes={[
        {
          ref: "sp/m1",
          depth: 0,
          kind: "model",
          position: 1,
          serving: true,
          market: {
            model: "m1",
            input: 0.9,
            output: 1.8,
            cache_read: null,
            cache_write: null,
            direct_input: 1,
            direct_output: 2,
            direct_cache_read: null,
            direct_cache_write: null,
            healthy_sellers: 4,
            discount_pct: 10,
            trend: null,
          },
        },
      ]}
    />,
  );
  const item = screen.getByRole("listitem");
  expect(item).toHaveTextContent("$0.90");
  expect(item).toHaveTextContent("$1.80");
  expect(item).toHaveTextContent("4 sellers");
});

test("renders the cost table, pick line, reason, and mix when cost is present; unpriced fields show —", () => {
  render(
    <ChainPreview
      isLoading={false}
      targets={2}
      nodes={[
        { ref: "sp/cheap", depth: 0, kind: "model", position: 1, serving: true },
        { ref: "up-a/m", depth: 0, kind: "model", position: 2 },
      ]}
      cost={{
        mix: { in: 0.75, out: 0.25, cache: 0 },
        mix_source: "default",
        pick: "sp/cheap",
        reason: "Cheapest live member at this alias's token mix.",
        members: [
          {
            ref: "sp/cheap",
            state: "priced",
            effective_usd_per_mtok: 0.176,
            discount_pct: 25,
            trend: "down",
            healthy_sellers: 4,
          },
          {
            ref: "up-a/m",
            state: "unpriced",
          },
        ],
      }}
    />,
  );

  expect(screen.getByText(/New sessions go to/)).toHaveTextContent(
    "New sessions go to sp/cheap: Cheapest live member at this alias's token mix.",
  );
  expect(screen.getByText("sp/cheap", { selector: "strong" })).toBeInTheDocument();

  const table = screen.getByRole("grid", { name: "Cost ranking" });
  const rows = within(table).getAllByRole("row");
  expect(rows).toHaveLength(3);
  expect(rows[0]).toHaveTextContent("Member");
  expect(rows[0]).toHaveTextContent("$/1M tokens");
  expect(rows[0]).toHaveTextContent("Discount");
  expect(rows[0]).toHaveTextContent("Trend");
  expect(rows[0]).toHaveTextContent("Healthy sellers");
  expect(rows[0]).toHaveTextContent("State");

  expect(rows[1]).toHaveTextContent("sp/cheap");
  expect(rows[1]).toHaveTextContent("$0.18");
  expect(rows[1]).toHaveTextContent("25%");
  expect(rows[1]).toHaveTextContent("down");
  expect(rows[1]).toHaveTextContent("4");
  expect(rows[1]).toHaveTextContent("priced");

  expect(within(rows[2]!).getByRole("rowheader")).toHaveTextContent("up-a/m");
  const unpricedCells = within(rows[2]!).getAllByRole("gridcell");
  expect(unpricedCells).toHaveLength(5);
  expect(unpricedCells[0]).toHaveTextContent("—");
  expect(unpricedCells[1]).toHaveTextContent("—");
  expect(unpricedCells[2]).toHaveTextContent("—");
  expect(unpricedCells[3]).toHaveTextContent("—");
  expect(unpricedCells[4]).toHaveTextContent("unpriced");

  expect(screen.getByText("Mix: in 0.75 · out 0.25 · cache 0 (default)")).toBeInTheDocument();
});

test("handles an empty pick cleanly and omits cost table when cost is absent", () => {
  const { rerender } = render(
    <ChainPreview
      isLoading={false}
      targets={1}
      nodes={[{ ref: "sp/a", depth: 0, kind: "model", position: 1, serving: true }]}
      cost={{
        mix: { in: 0.7, out: 0.1, cache: 0.2 },
        mix_source: "pinned",
        reason: "Every Surplus member has no healthy sellers: declared order.",
        members: [{ ref: "sp/a", state: "no-sellers", healthy_sellers: 0 }],
      }}
    />,
  );

  expect(screen.queryByText(/New sessions go to/)).toBeNull();
  expect(screen.getByText("Every Surplus member has no healthy sellers: declared order.")).toBeInTheDocument();
  expect(screen.getByText("Mix: in 0.7 · out 0.1 · cache 0.2 (pinned)")).toBeInTheDocument();

  rerender(
    <ChainPreview
      isLoading={false}
      targets={1}
      nodes={[{ ref: "sp/a", depth: 0, kind: "model", position: 1, serving: true }]}
    />,
  );
  expect(screen.queryByRole("grid", { name: "Cost ranking" })).toBeNull();
  expect(screen.queryByText(/Mix:/)).toBeNull();
});
