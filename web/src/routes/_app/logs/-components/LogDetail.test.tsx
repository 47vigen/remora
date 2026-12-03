import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import "../../../../test/dom-shims";
import type { LogDetail as Detail, LogEntry } from "../../../../client";
import { LogDetail } from "./LogDetail";

vi.setConfig({ testTimeout: 30_000 });

const ZWNJ = "‌";
const attempt = (over: Partial<LogEntry>): LogEntry => ({
  id: "a",
  attempt: 1,
  time: "2026-10-14T10:00:00Z",
  provider: "or",
  model: "x",
  status: "success",
  tokens: { prompt: 0, completion: 0, total: 0 },
  actual_cost_usd: null,
  equivalent_cost_usd: null,
  saving_usd: null,
  actual_state: null,
  equivalent_state: null,
  stream: false,
  ...over,
});
const log: Detail = {
  ...attempt({
    id: "l2",
    attempt: 2,
    parent_id: "l1",
    provider: "cp",
    model: "y",
    alias: "fast",
    key: "k1",
    latency_ms: 950,
  }),
  tokens: { prompt: 1200, completion: 340, total: 1540 },
  actual_cost_usd: 0.004,
  equivalent_cost_usd: 0.01,
  saving_usd: 0.006,
  actual_state: "estimated",
  equivalent_state: "exact",
  request: { messages: [{ role: "user", content: `می${ZWNJ}خواهم` }] },
  response: { choices: [{ message: { content: "سلام" } }] },
  fallback_path: [
    attempt({ id: "l1", status: "error", error: "429 Too Many Requests", latency_ms: 80 }),
    attempt({ id: "l2", attempt: 2, provider: "cp", model: "y", latency_ms: 950 }),
  ],
};

test("the overview shows who served the request and that it fell back", () => {
  render(<LogDetail log={log} isLoading={false} onClose={() => {}} />);
  const dialog = screen.getByRole("dialog");
  expect(within(dialog).getByText("cp/y")).toBeInTheDocument();
  expect(within(dialog).getByText("fallback")).toBeInTheDocument();
  expect(within(dialog).getByText("fast")).toBeInTheDocument();
  expect(within(dialog).getByText("950ms")).toBeInTheDocument();
  expect(within(dialog).getByText("1.2K → 340")).toBeInTheDocument();
  expect(within(dialog).getByText("Actual")).toBeInTheDocument();
  expect(within(dialog).getByText("$0.0040")).toBeInTheDocument();
  expect(within(dialog).getByText("Estimated from list prices")).toBeInTheDocument();
  expect(within(dialog).getByText("At list price")).toBeInTheDocument();
  expect(within(dialog).getByText("$0.01")).toBeInTheDocument();
  expect(within(dialog).getByText("Saved")).toBeInTheDocument();
  expect(within(dialog).getByText("$0.0060")).toBeInTheDocument();
});

test("unpriced log detail shows Unpriced instead of $0", () => {
  render(
    <LogDetail
      log={{
        ...log,
        actual_cost_usd: null,
        equivalent_cost_usd: null,
        saving_usd: null,
        actual_state: "unpriced",
        equivalent_state: "unpriced",
      }}
      isLoading={false}
      onClose={() => {}}
    />,
  );
  const dialog = screen.getByRole("dialog");
  expect(within(dialog).getAllByText("Unpriced")).toHaveLength(2);
  expect(within(dialog).queryByText("$0")).not.toBeInTheDocument();
});

test("the fallback path lists attempts in order and marks the served one", async () => {
  render(<LogDetail log={log} isLoading={false} onClose={() => {}} />);
  await userEvent.click(screen.getByRole("tab", { name: "Fallback path" }));
  const items = within(screen.getByRole("tabpanel")).getAllByRole("listitem");
  expect(items).toHaveLength(2);
  expect(items[0]).toHaveTextContent("or/x");
  expect(items[0]).toHaveTextContent("429 Too Many Requests");
  expect(items[0]).not.toHaveTextContent("Served");
  expect(items[1]).toHaveTextContent("cp/y");
  expect(items[1]).toHaveTextContent("Served");
});

test("bodies render left to right as code and keep Persian text", async () => {
  render(<LogDetail log={log} isLoading={false} onClose={() => {}} />);
  await userEvent.click(screen.getByRole("tab", { name: "Request" }));
  const req = within(screen.getByRole("tabpanel")).getByText((_, el) => el?.tagName === "PRE");
  expect(req).toHaveAttribute("dir", "ltr");
  expect(req.textContent).toContain(`می${ZWNJ}خواهم`);
  await userEvent.click(screen.getByRole("tab", { name: "Response" }));
  const res = within(screen.getByRole("tabpanel")).getByText((_, el) => el?.tagName === "PRE");
  expect(res).toHaveAttribute("dir", "ltr");
  expect(res.textContent).toContain("سلام");
});

test("a streamed response is shown raw with a note", async () => {
  const sse = `data: {"choices":[{"delta":{"content":"سلام"}}]}\n\ndata: [DONE]\n\n`;
  render(
    <LogDetail
      log={{ ...log, stream: true, response: sse as unknown as Detail["response"] }}
      isLoading={false}
      onClose={() => {}}
    />,
  );
  await userEvent.click(screen.getByRole("tab", { name: "Response" }));
  const panel = screen.getByRole("tabpanel");
  expect(within(panel).getByText("Streamed response, shown as received.")).toBeInTheDocument();
  expect(within(panel).getByText((_, el) => el?.tagName === "PRE").textContent).toBe(sse);
});

test("the overview names the key, falling back to its id", () => {
  const { rerender } = render(<LogDetail log={{ ...log, key_name: "ci" }} isLoading={false} onClose={() => {}} />);
  expect(within(screen.getByRole("dialog")).getByText("ci")).toBeInTheDocument();
  rerender(<LogDetail log={log} isLoading={false} onClose={() => {}} />);
  expect(within(screen.getByRole("dialog")).getByText("k1")).toBeInTheDocument();
});

test("an error shows in an alert above the tabs, and a body can be unwrapped", async () => {
  render(<LogDetail log={{ ...log, status: "error", error: "upstream 500" }} isLoading={false} onClose={() => {}} />);
  expect(within(screen.getByRole("dialog")).getByText("upstream 500")).toBeInTheDocument();
  await userEvent.click(screen.getByRole("tab", { name: "Request" }));
  const pre = within(screen.getByRole("tabpanel")).getByText((_, el) => el?.tagName === "PRE");
  expect(pre).toHaveClass("whitespace-pre-wrap");
  await userEvent.click(screen.getByRole("button", { name: "Wrap" }));
  expect(pre).toHaveClass("whitespace-pre");
  expect(pre).not.toHaveClass("whitespace-pre-wrap");
});
