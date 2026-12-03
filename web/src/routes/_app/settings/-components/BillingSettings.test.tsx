import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import "../../../../test/dom-shims";
import { client } from "../../../../client/client.gen";
import { BillingSettings } from "./BillingSettings";

afterEach(() => client.setConfig({ baseUrl: "", fetch: undefined }));

function mount(handler: (req: Request, url: URL) => Response | undefined | Promise<Response | undefined>) {
  const requests: Request[] = [];
  client.setConfig({
    baseUrl: "http://localhost",
    fetch: async (input) => {
      const req = input as Request;
      requests.push(req.clone());
      const url = new URL(req.url);
      const res = await handler(req, url);
      if (res) return res;
      return Response.json({ error: { message: "not found", type: "not_found", code: "not_found" } }, { status: 404 });
    },
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const view = render(
    <QueryClientProvider client={queryClient}>
      <BillingSettings />
    </QueryClientProvider>,
  );
  return { ...view, queryClient, requests };
}

test("choosing free for up-a sends PUT /api/billing and shows default hint", async () => {
  const { requests } = mount(async (req, url) => {
    if (url.pathname === "/api/billing" && req.method === "GET") {
      return Response.json({
        items: [{ provider: "up-a", mode: "metered", default: true, monthly_fee_usd: null }],
        history: [],
      });
    }
    if (url.pathname === "/api/billing" && req.method === "PUT") {
      return Response.json({
        items: [{ provider: "up-a", mode: "free", default: false, monthly_fee_usd: null }],
        history: [],
      });
    }
    if (url.pathname === "/api/price-overrides" && req.method === "GET") {
      return Response.json({ items: [] });
    }
  });

  const row = await screen.findByRole("row", { name: /up-a/ });
  expect(within(row).getByText("default")).toBeInTheDocument();

  await userEvent.click(within(row).getByRole("button", { name: /Billing mode for up-a/ }));
  await userEvent.click(await screen.findByRole("option", { name: "free" }));

  await userEvent.click(screen.getByRole("button", { name: "Save billing" }));
  await waitFor(() =>
    expect(requests.some((r) => r.method === "PUT" && new URL(r.url).pathname === "/api/billing")).toBe(true),
  );

  const put = requests.find((r) => r.method === "PUT" && new URL(r.url).pathname === "/api/billing")!;
  expect(await put.json()).toEqual({ items: [{ provider: "up-a", mode: "free" }] });
});

test("monthly fee field is disabled for metered and enabled for subscription", async () => {
  const { requests } = mount(async (req, url) => {
    if (url.pathname === "/api/billing" && req.method === "GET") {
      return Response.json({
        items: [
          { provider: "up-a", mode: "metered", default: true, monthly_fee_usd: null },
          { provider: "sub-a", mode: "subscription", default: true, monthly_fee_usd: null },
        ],
        history: [],
      });
    }
    if (url.pathname === "/api/billing" && req.method === "PUT") {
      return Response.json({
        items: [
          { provider: "up-a", mode: "metered", default: true, monthly_fee_usd: null },
          { provider: "sub-a", mode: "subscription", default: false, monthly_fee_usd: 20 },
        ],
        history: [],
      });
    }
    if (url.pathname === "/api/price-overrides" && req.method === "GET") {
      return Response.json({ items: [] });
    }
  });

  const meteredInput = await screen.findByRole("textbox", { name: "Monthly fee for up-a" });
  expect(meteredInput).toBeDisabled();

  const subInput = screen.getByRole("textbox", { name: "Monthly fee for sub-a" });
  expect(subInput).toBeEnabled();

  await userEvent.clear(subInput);
  await userEvent.type(subInput, "20");
  await userEvent.click(screen.getByRole("button", { name: "Save billing" }));

  await waitFor(() =>
    expect(requests.some((r) => r.method === "PUT" && new URL(r.url).pathname === "/api/billing")).toBe(true),
  );
  const put = requests.find((r) => r.method === "PUT" && new URL(r.url).pathname === "/api/billing")!;
  expect(await put.json()).toEqual({
    items: [
      { provider: "up-a", mode: "metered" },
      { provider: "sub-a", mode: "subscription", monthly_fee_usd: 20 },
    ],
  });
});

test("a bad price_as shows the API 400 message", async () => {
  const apiMessage = 'price_as must be "<source>/<model>"; got "bad"';
  mount(async (req, url) => {
    if (url.pathname === "/api/billing" && req.method === "GET") {
      return Response.json({ items: [], history: [] });
    }
    if (url.pathname === "/api/price-overrides" && req.method === "GET") {
      return Response.json({ items: [] });
    }
    if (url.pathname === "/api/price-overrides" && req.method === "PUT") {
      return Response.json(
        { error: { type: "invalid_request_error", code: "invalid_request", message: apiMessage } },
        { status: 400 },
      );
    }
  });

  await userEvent.click(await screen.findByRole("button", { name: "Add override" }));
  await userEvent.type(screen.getByRole("textbox", { name: "Override provider 1" }), "up-a");
  await userEvent.type(screen.getByRole("textbox", { name: "Override model 1" }), "m1");
  await userEvent.type(screen.getByRole("textbox", { name: "Price as 1" }), "bad");
  await userEvent.click(screen.getByRole("button", { name: "Save overrides" }));

  const alert = await screen.findByRole("alert");
  expect(alert).toHaveTextContent(apiMessage);
});

test("monthly history renders months and the caption", async () => {
  mount(async (_req, url) => {
    if (url.pathname === "/api/billing") {
      return Response.json({
        items: [],
        history: [
          {
            month: "2026-11",
            provider: "up-a",
            actual_cost_usd: 1.5,
            equivalent_cost_usd: 4,
            saving_usd: 2.5,
            unpriced: { actual: 0, equivalent: 0 },
          },
          {
            month: "2026-10",
            provider: "sub-a",
            actual_cost_usd: 0,
            equivalent_cost_usd: 12,
            saving_usd: 12,
            unpriced: { actual: 0, equivalent: 1 },
          },
        ],
      });
    }
    if (url.pathname === "/api/price-overrides") {
      return Response.json({ items: [] });
    }
  });

  expect(await screen.findByText("2026-11")).toBeInTheDocument();
  expect(screen.getByText("2026-10")).toBeInTheDocument();
  expect(screen.getByText("Per-request cost; subscription fees not included")).toBeInTheDocument();
  const novRow = screen.getByRole("row", { name: /2026-11/ });
  expect(within(novRow).getByText("$1.50")).toBeInTheDocument();
  expect(within(novRow).getByText("$4.00")).toBeInTheDocument();
  expect(within(novRow).getByText("$2.50")).toBeInTheDocument();
});

test("surplus provider offers surplus mode even when overridden, while non-surplus providers do not", async () => {
  const { requests } = mount(async (req, url) => {
    if (url.pathname === "/api/providers" && req.method === "GET") {
      return Response.json({
        items: [
          { name: "sp", kind: "surplus", keys: [] },
          { name: "up-a", kind: "openai-compatible", base_url: "https://example.invalid/v1", keys: [] },
        ],
      });
    }
    if (url.pathname === "/api/billing" && req.method === "GET") {
      return Response.json({
        items: [
          { provider: "sp", mode: "free", default: false, monthly_fee_usd: null },
          { provider: "up-a", mode: "metered", default: true, monthly_fee_usd: null },
        ],
        history: [],
      });
    }
    if (url.pathname === "/api/billing" && req.method === "PUT") {
      return Response.json({
        items: [
          { provider: "sp", mode: "surplus", default: true, monthly_fee_usd: null },
          { provider: "up-a", mode: "metered", default: true, monthly_fee_usd: null },
        ],
        history: [],
      });
    }
    if (url.pathname === "/api/price-overrides" && req.method === "GET") {
      return Response.json({ items: [] });
    }
  });

  const spRow = await screen.findByRole("row", { name: /sp/ });
  await userEvent.click(within(spRow).getByRole("button", { name: /Billing mode for sp/ }));
  const surplusOpt = await screen.findByRole("option", { name: "surplus" });
  await userEvent.click(surplusOpt);

  // Non-surplus provider must not offer "surplus".
  const upRow = screen.getByRole("row", { name: /up-a/ });
  await userEvent.click(within(upRow).getByRole("button", { name: /Billing mode for up-a/ }));
  await screen.findByRole("option", { name: "free" });
  expect(screen.queryByRole("option", { name: "surplus" })).not.toBeInTheDocument();
  await userEvent.keyboard("{Escape}");

  await userEvent.click(screen.getByRole("button", { name: "Save billing" }));
  await waitFor(() =>
    expect(requests.some((r) => r.method === "PUT" && new URL(r.url).pathname === "/api/billing")).toBe(true),
  );
  const put = requests.find((r) => r.method === "PUT" && new URL(r.url).pathname === "/api/billing")!;
  expect(await put.json()).toEqual({
    items: [
      { provider: "sp", mode: "surplus" },
      { provider: "up-a", mode: "metered" },
    ],
  });
});
