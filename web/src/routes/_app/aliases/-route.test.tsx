import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { client } from "../../../client/client.gen";
import { describeRequest, renderRoute } from "../../../test/render-route";

afterEach(() => client.setConfig({ baseUrl: "", fetch: undefined }));

const fast = { name: "fast", kind: "chat", members: ["or/x", "free"], capabilities: ["tools"], context_window: 8000 };
const list = { items: [fast], total: 1 };
const cooling = {
  items: [{ provider: "or", model: "x", until: "2026-10-14T10:30:00Z", reason: "429", aliases: ["fast"] }],
  total: 1,
};

test("the list sends paging and filters and shows chain and cooling counts", async () => {
  const { requests } = renderRoute("/aliases?page=2&pageSize=50&kind=chat&q=fa", (_req, url) => {
    if (url.pathname === "/api/aliases") return Response.json({ items: [fast], total: 51 });
    if (url.pathname === "/api/cooling") return Response.json(cooling);
    if (url.pathname === "/api/aliases/fast/chain")
      return Response.json({
        targets: [
          { provider: "or", model: "x" },
          { provider: "cp", model: "y" },
          { provider: "cp", model: "z" },
        ],
      });
  });
  const row = await screen.findByRole("row", { name: /fast/ });
  await waitFor(() => expect(within(row).getByText("3")).toBeInTheDocument());
  expect(within(row).getByText("1 cooling")).toBeInTheDocument();
  expect(requests.map(describeRequest)).toContain("GET /api/aliases?limit=50&offset=50&q=fa&kind=chat");
});

test("the editor loads the alias, previews the chain and saves the draft", async () => {
  let stored = fast;
  const { requests, router } = renderRoute("/aliases/fast", async (req, url) => {
    if (url.pathname === "/api/aliases/fast" && req.method === "GET") return Response.json(stored);
    if (url.pathname === "/api/aliases/fast" && req.method === "PUT") {
      stored = await req.json();
      return Response.json(stored);
    }
    if (url.pathname === "/api/aliases") return Response.json(list);
    if (url.pathname === "/api/cooling") return Response.json(cooling);
    if (url.pathname === "/api/providers") return Response.json({ items: [], total: 0 });
    if (url.pathname === "/api/accounts") return Response.json({ items: [], total: 0 });
    if (url.pathname === "/api/aliases/compile")
      return Response.json({ targets: [{ provider: "or", model: "x", cooling_until: "2026-10-14T10:30:00Z" }] });
  });
  expect(await screen.findByRole("heading", { name: "fast" })).toBeInTheDocument();
  const preview = screen.getByRole("heading", { name: "Fallback chain" }).closest("section")!;
  await waitFor(() => expect(within(preview).getByText("Compiles to 1 target")).toBeInTheDocument());
  const nodes = within(preview).getAllByRole("listitem");
  expect(nodes.map((n) => n.textContent)).toEqual([expect.stringContaining("or/x"), expect.stringContaining("free")]);
  expect(nodes[0]).toHaveTextContent("Cooling");
  expect(nodes[1]).toHaveTextContent("Unresolved");
  expect(requests.filter((r) => r.url.endsWith("/api/aliases/compile"))).toHaveLength(1);
  expect(screen.queryByText("Unsaved changes")).toBeNull();
  expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  const members = screen.getByRole("listbox", { name: "Members" });
  expect(
    within(members)
      .getAllByRole("option")
      .map((o) => o.textContent),
  ).toEqual([expect.stringContaining("or/x"), expect.stringContaining("free")]);
  expect(within(within(members).getAllByRole("option")[0]!).getByText("cooling")).toBeInTheDocument();

  await userEvent.click(screen.getByRole("button", { name: "Remove free" }));
  expect(screen.getByText("Unsaved changes")).toBeInTheDocument();
  const save = screen.getByRole("button", { name: "Save" });
  expect(save).toBeEnabled();
  await userEvent.click(save);
  await waitFor(() => expect(requests.some((r) => r.method === "PUT")).toBe(true));
  const put = requests.find((r) => r.method === "PUT")!;
  expect(describeRequest(put)).toBe("PUT /api/aliases/fast");
  expect(await put.json()).toEqual({ ...fast, members: ["or/x"], strategy: "priority" });
  await waitFor(() => expect(screen.queryByText("Unsaved changes")).not.toBeInTheDocument());
  expect(save).toBeDisabled();
  expect(router.state.location.pathname).toBe("/aliases/fast");
});

test("choosing a strategy saves it", async () => {
  const { requests } = renderRoute("/aliases/fast", async (req, url) => {
    if (url.pathname === "/api/aliases/fast" && req.method === "GET") return Response.json(fast);
    if (url.pathname === "/api/aliases/fast" && req.method === "PUT") return Response.json(await req.json());
    if (url.pathname === "/api/aliases") return Response.json(list);
    if (url.pathname === "/api/cooling") return Response.json(cooling);
    if (url.pathname === "/api/aliases/compile") return Response.json({ targets: [] });
    if (url.pathname === "/api/stats") return Response.json({ groups: [] });
    if (["/api/providers", "/api/accounts", "/api/cooling"].includes(url.pathname))
      return Response.json({ items: [], total: 0 });
  });
  expect(await screen.findByRole("heading", { name: "fast" })).toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: /Strategy/ }));
  await userEvent.click(await screen.findByRole("option", { name: /Least used/ }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(requests.some((r) => r.method === "PUT")).toBe(true));
  expect(await requests.find((r) => r.method === "PUT")!.json()).toMatchObject({ strategy: "least-used" });
});

test("a new alias with no members is not sent", async () => {
  const { requests } = renderRoute("/aliases/new", (_req, url) => {
    if (url.pathname === "/api/aliases") return Response.json(list);
    if (url.pathname === "/api/stats") return Response.json({ groups: [] });
    if (["/api/providers", "/api/accounts", "/api/cooling"].includes(url.pathname))
      return Response.json({ items: [], total: 0 });
  });
  expect(await screen.findByRole("button", { name: "Create alias" })).toBeEnabled();
  await userEvent.type(screen.getByRole("textbox", { name: "Name" }), "slow");
  await userEvent.click(screen.getByRole("button", { name: "Create alias" }));
  expect(await screen.findByText("Add at least one member.")).toBeInTheDocument();
  expect(requests.some((r) => r.method === "POST")).toBe(false);
});

test("leaving a dirty editor can be canceled or confirmed", async () => {
  const { router } = renderRoute("/aliases/fast", (_req, url) => {
    if (url.pathname === "/api/aliases/fast") return Response.json(fast);
    if (url.pathname === "/api/aliases") return Response.json(list);
    if (["/api/aliases/compile", "/api/aliases/fast/chain"].includes(url.pathname))
      return Response.json({ targets: [] });
    if (url.pathname === "/api/stats") return Response.json({ groups: [] });
    if (["/api/providers", "/api/accounts", "/api/cooling"].includes(url.pathname))
      return Response.json({ items: [], total: 0 });
  });
  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: "Remove free" }));
  const back = () => screen.getAllByRole("link", { name: "Aliases" }).find((link) => !link.closest("nav"))!;
  await user.click(back());
  const dialog = await screen.findByRole("alertdialog", { name: "Discard unsaved changes?" });
  expect(router.state.location.pathname).toBe("/aliases/fast");
  await user.click(within(dialog).getByRole("button", { name: "Keep editing" }));
  await waitFor(() => expect(dialog).not.toBeInTheDocument());
  expect(screen.getByText("Unsaved changes")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Remove free" })).not.toBeInTheDocument();
  await user.click(back());
  await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Discard changes" }));
  await waitFor(() => expect(router.state.location.pathname).toBe("/aliases"));
});

test("the member row shows last-hour model success beside cooling", async () => {
  const started = Date.now();
  const { requests } = renderRoute("/aliases/fast", (_req, url) => {
    if (url.pathname === "/api/aliases/fast") return Response.json(fast);
    if (url.pathname === "/api/cooling") return Response.json(cooling);
    if (url.pathname === "/api/aliases/compile") return Response.json({ targets: [] });
    if (url.pathname === "/api/stats")
      return Response.json({
        groups: [
          { name: "other/x", summary: { requests: 10, error_rate: 0.4 } },
          { name: "or/x", summary: { requests: 4, error_rate: 0.25 } },
        ],
      });
    if (["/api/providers", "/api/accounts", "/api/aliases"].includes(url.pathname))
      return Response.json({ items: [], total: 0 });
  });
  const members = within(await screen.findByRole("listbox", { name: "Members" }));
  const [modelRow, aliasRow] = members.getAllByRole("option");
  const model = within(modelRow!);
  expect(await model.findByText("75% success")).toBeInTheDocument();
  expect(model.getByText("cooling")).toBeInTheDocument();
  expect(within(aliasRow!).getByText("No model stats")).toBeInTheDocument();
  const query = new URL(
    requests.find((r) => {
      const u = new URL(r.url);
      return u.pathname === "/api/stats" && u.searchParams.has("group_by");
    })!.url,
  ).searchParams;
  expect(query.get("group_by")).toBe("model");
  expect(query.get("groups_only")).toBe("true");
  const from = Date.parse(query.get("from")!);
  expect(from).toBeGreaterThanOrEqual(started - 3_600_000);
  expect(from).toBeLessThanOrEqual(Date.now() - 3_600_000);
});

test("the alias editor shows actual, list-price, and saved cost over the last 24 hours", async () => {
  renderRoute("/aliases/fast", (_req, url) => {
    if (url.pathname === "/api/aliases/fast") return Response.json(fast);
    if (url.pathname === "/api/cooling") return Response.json(cooling);
    if (url.pathname === "/api/aliases/compile") return Response.json({ targets: [] });
    if (url.pathname === "/api/stats") {
      if (url.searchParams.get("alias") === "fast") {
        return Response.json({
          summary: {
            requests: 12,
            errors: 0,
            error_rate: 0,
            prompt_tokens: 1000,
            completion_tokens: 200,
            total_tokens: 1200,
            cost_usd: 1.5,
            actual_cost_usd: 1.5,
            equivalent_cost_usd: 4,
            saving_usd: 2.5,
            fees_usd: 0,
            unpriced: { actual: 0, equivalent: 0 },
          },
          series: [],
          groups: [],
        });
      }
      return Response.json({ groups: [] });
    }
    if (["/api/providers", "/api/accounts", "/api/aliases"].includes(url.pathname))
      return Response.json({ items: [], total: 0 });
  });
  expect(await screen.findByText("Actual")).toBeInTheDocument();
  expect(screen.getByText("$1.50")).toBeInTheDocument();
  expect(screen.getByText("At list price")).toBeInTheDocument();
  expect(screen.getByText("$4.00")).toBeInTheDocument();
  expect(screen.getByText("Saved")).toBeInTheDocument();
  expect(screen.getByText("$2.50")).toBeInTheDocument();
});

test("lists Surplus models in AddCombo, shows ChainPreview market prices, and marks sp/* cooling", async () => {
  const spAlias = { name: "smart", kind: "chat", members: ["sp/alpha"], capabilities: [] };
  renderRoute("/aliases/smart", (_req, url) => {
    if (url.pathname === "/api/aliases/smart") return Response.json(spAlias);
    if (url.pathname === "/api/aliases") return Response.json({ items: [spAlias], total: 1 });
    if (url.pathname === "/api/providers")
      return Response.json({ items: [{ name: "sp", kind: "surplus", key_count: 1, status: "ok" }], total: 1 });
    if (url.pathname === "/api/providers/sp/models") return Response.json({ models: ["sp/alpha", "sp/beta"] });
    if (url.pathname === "/api/accounts") return Response.json({ items: [], total: 0 });
    if (url.pathname === "/api/cooling")
      return Response.json({
        items: [{ provider: "sp", model: "*", until: "2026-12-03T12:00:00Z", reason: "402", aliases: ["smart"] }],
        total: 1,
      });
    if (url.pathname === "/api/aliases/compile")
      return Response.json({
        targets: [
          {
            provider: "sp",
            model: "alpha",
            cooling_until: "2026-12-03T12:00:00Z",
            market: {
              model: "alpha",
              input: 0.9,
              output: 1.8,
              cache_read: null,
              cache_write: null,
              direct_input: 1,
              direct_output: 2,
              direct_cache_read: null,
              direct_cache_write: null,
              healthy_sellers: 5,
              discount_pct: 10,
              trend: null,
            },
          },
        ],
      });
    if (url.pathname === "/api/stats") return Response.json({ groups: [] });
  });

  const members = await screen.findByRole("listbox", { name: "Members" });
  expect(await within(members).findByText("whole provider (no credit)")).toBeInTheDocument();

  const preview = screen.getByRole("heading", { name: "Fallback chain" }).closest("section")!;
  await waitFor(() => expect(within(preview).getByText(/5 sellers/)).toBeInTheDocument());
  expect(within(preview).getByText(/\$0\.90/)).toBeInTheDocument();

  const box = screen.getByRole("combobox", { name: "Add member" });
  await userEvent.type(box, "beta");
  expect(await screen.findByRole("option", { name: "sp/beta" })).toBeInTheDocument();
});

test("choosing Cost and pinning a token mix saves cost_mix, and switching away clears it", async () => {
  const { requests } = renderRoute("/aliases/fast", async (req, url) => {
    if (url.pathname === "/api/aliases/fast" && req.method === "GET") return Response.json(fast);
    if (url.pathname === "/api/aliases/fast" && req.method === "PUT") return Response.json(await req.json());
    if (url.pathname === "/api/aliases") return Response.json(list);
    if (url.pathname === "/api/cooling") return Response.json(cooling);
    if (url.pathname === "/api/aliases/compile") return Response.json({ targets: [] });
    if (url.pathname === "/api/stats") return Response.json({ groups: [] });
    if (["/api/providers", "/api/accounts"].includes(url.pathname)) return Response.json({ items: [], total: 0 });
  });

  expect(await screen.findByRole("heading", { name: "fast" })).toBeInTheDocument();
  expect(screen.queryByRole("switch", { name: "Pin the mix" })).toBeNull();

  await userEvent.click(screen.getByRole("button", { name: /Strategy/ }));
  await userEvent.click(await screen.findByRole("option", { name: /Cost/ }));

  const pinSwitch = await screen.findByRole("switch", { name: "Pin the mix" });
  expect(pinSwitch).not.toBeChecked();
  await userEvent.click(pinSwitch);

  const inputField = screen.getByRole("textbox", { name: "Input" });
  const outputField = screen.getByRole("textbox", { name: "Output" });
  const cacheField = screen.getByRole("textbox", { name: "Cache read" });

  await userEvent.clear(inputField);
  await userEvent.type(inputField, "0.7");
  await userEvent.clear(outputField);
  await userEvent.type(outputField, "0.1");
  await userEvent.clear(cacheField);
  await userEvent.type(cacheField, "0.2");
  await userEvent.click(screen.getByRole("button", { name: "Save" }));

  await waitFor(() => expect(requests.some((r) => r.method === "PUT")).toBe(true));
  const put = requests.find((r) => r.method === "PUT")!;
  expect(await put.json()).toMatchObject({
    strategy: "cost",
    cost_mix: { in: 0.7, out: 0.1, cache: 0.2 },
  });

  await userEvent.click(screen.getByRole("button", { name: /Strategy/ }));
  await userEvent.click(await screen.findByRole("option", { name: /Random/ }));
  expect(screen.queryByRole("switch", { name: "Pin the mix" })).toBeNull();

  await userEvent.click(screen.getByRole("button", { name: /Strategy/ }));
  await userEvent.click(await screen.findByRole("option", { name: /Cost/ }));
  expect(await screen.findByRole("switch", { name: "Pin the mix" })).not.toBeChecked();
  await userEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(requests.filter((r) => r.method === "PUT")).toHaveLength(2));
  expect(await requests.filter((r) => r.method === "PUT")[1]!.json()).toMatchObject({
    strategy: "cost",
    cost_mix: null,
  });
});

test("cost alias compile preview renders the cost table", async () => {
  const costAlias = { name: "smart", kind: "chat", strategy: "cost", members: ["sp/cheap", "up/m"], capabilities: [] };
  renderRoute("/aliases/smart", (_req, url) => {
    if (url.pathname === "/api/aliases/smart") return Response.json(costAlias);
    if (url.pathname === "/api/aliases") return Response.json({ items: [costAlias], total: 1 });
    if (url.pathname === "/api/aliases/compile")
      return Response.json({
        targets: [
          { provider: "sp", model: "cheap" },
          { provider: "up", model: "m" },
        ],
        cost: {
          mix: { in: 0.75, out: 0.25, cache: 0 },
          mix_source: "default",
          pick: "sp/cheap",
          reason: "Cheapest live member at this alias's token mix.",
          members: [
            {
              ref: "sp/cheap",
              state: "priced",
              effective_usd_per_mtok: 0.25,
              discount_pct: 20,
              trend: "flat",
              healthy_sellers: 3,
            },
            { ref: "up/m", state: "unpriced" },
          ],
        },
      });
    if (url.pathname === "/api/stats") return Response.json({ groups: [] });
    if (["/api/providers", "/api/accounts", "/api/cooling"].includes(url.pathname))
      return Response.json({ items: [], total: 0 });
  });

  const preview = (await screen.findByRole("heading", { name: "Fallback chain" })).closest("section")!;
  await waitFor(() => expect(within(preview).getByRole("grid", { name: "Cost ranking" })).toBeInTheDocument());
  expect(within(preview).getByText(/New sessions go to/)).toHaveTextContent("New sessions go to sp/cheap");
  expect(within(preview).getByText("Mix: in 0.75 · out 0.25 · cache 0 (default)")).toBeInTheDocument();
});

test("the alias editor shows last-hour traffic and fallback rate under the chain", async () => {
  renderRoute("/aliases/fast", (_req, url) => {
    if (url.pathname === "/api/aliases/fast") return Response.json(fast);
    if (url.pathname === "/api/cooling") return Response.json(cooling);
    if (url.pathname === "/api/aliases/compile") return Response.json({ targets: [] });
    if (url.pathname === "/api/stats" && url.searchParams.get("alias") === "fast") {
      return Response.json({
        from: "",
        to: "",
        series: [],
        groups: [],
        summary: {
          requests: 20,
          errors: 2,
          error_rate: 0.1,
          prompt_tokens: 0,
          completion_tokens: 0,
          total_tokens: 0,
          cost_usd: 0,
          actual_cost_usd: 0,
          equivalent_cost_usd: 0,
          saving_usd: 0,
          fees_usd: 0,
          unpriced: { actual: 0, equivalent: 0 },
        },
      });
    }
    if (url.pathname === "/api/stats") return Response.json({ groups: [] });
    if (["/api/providers", "/api/accounts", "/api/aliases"].includes(url.pathname))
      return Response.json({ items: [], total: 0 });
  });

  expect(await screen.findByText("Fell back")).toBeInTheDocument();
  expect(screen.getByText("10.0%")).toBeInTheDocument();
  expect(screen.getByText(/first member failed/i)).toBeInTheDocument();
});
