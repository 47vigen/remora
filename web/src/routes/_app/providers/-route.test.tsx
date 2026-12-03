import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { client } from "../../../client/client.gen";
import { renderRoute } from "../../../test/render-route";

afterEach(() => client.setConfig({ baseUrl: "", fetch: undefined }));

const local = {
  name: "local",
  kind: "openai-compatible",
  base_url: "http://h",
  key_count: 1,
  status: "ok",
  keys: [{ name: "main" }],
};

test("the list opens the editor from ?edit= and the row menu", async () => {
  const { router } = renderRoute("/providers", (_req, url) => {
    if (url.pathname === "/api/providers") return Response.json({ items: [local], total: 1 });
    if (url.pathname === "/api/accounts") return Response.json({ items: [], total: 0 });
  });
  const row = await screen.findByRole("article", { name: "local" });
  await userEvent.click(within(row).getByRole("button", { name: "Actions for local" }));
  await userEvent.click(await screen.findByRole("menuitem", { name: "Edit" }));
  await waitFor(() => expect(router.state.location.search).toMatchObject({ edit: "local" }));
  expect(await screen.findByRole("heading", { name: "Edit local" })).toBeInTheDocument();
});

test("the detail page shows the facts and keys, edits in a drawer and returns to the list after delete", async () => {
  const { router, requests } = renderRoute("/providers/local", (req, url) => {
    if (url.pathname === "/api/providers/local" && req.method === "DELETE") return new Response(null, { status: 204 });
    if (url.pathname === "/api/providers/local") return Response.json(local);
    if (url.pathname === "/api/providers") return Response.json({ items: [], total: 0 });
    if (url.pathname === "/api/accounts") return Response.json({ items: [], total: 0 });
  });
  expect(await screen.findByRole("heading", { name: /local/ })).toBeInTheDocument();
  expect(within(screen.getByRole("main")).getByRole("link", { name: "Providers" })).toHaveAttribute(
    "href",
    "/providers",
  );
  expect(await screen.findByText("http://h")).toBeInTheDocument();
  expect(screen.getByText("main")).toBeInTheDocument();

  await userEvent.click(screen.getByRole("button", { name: "Edit" }));
  await waitFor(() => expect(router.state.location.search).toMatchObject({ edit: "1" }));
  expect(await screen.findByRole("heading", { name: "Edit local" })).toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(router.state.location.search).not.toHaveProperty("edit"));

  await userEvent.click(screen.getByRole("button", { name: "Delete" }));
  await userEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Delete" }));
  await waitFor(() => expect(router.state.location.pathname).toBe("/providers"));
  expect(requests.some((r) => r.method === "DELETE")).toBe(true);
});

test("a subscription provider sets its strategy and says when priorities do not apply", async () => {
  const { requests } = renderRoute("/providers/codex", async (req, url) => {
    if (url.pathname === "/api/accounts/strategies" && req.method === "GET")
      return Response.json({ items: [{ provider: "codex", strategy: "round-robin" }], total: 1 });
    if (url.pathname === "/api/accounts/strategies/codex" && req.method === "PUT") {
      const body = (await req.json()) as { strategy: string };
      return Response.json({ provider: "codex", ...body });
    }
    if (url.pathname.startsWith("/api/")) return Response.json({ items: [], total: 0 });
  });
  expect(await screen.findByText(/Account priorities do not apply/)).toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: /Strategy/ }));
  await userEvent.click(await screen.findByRole("option", { name: /Fill first/ }));
  await waitFor(() => expect(requests.some((r) => r.method === "PUT")).toBe(true));
  const put = requests.find((r) => r.method === "PUT")!;
  expect(new URL(put.url).pathname).toBe("/api/accounts/strategies/codex");
  expect(await put.json()).toEqual({ strategy: "fill-first" });
});

test("the status filter and provider chips use the same health labels", async () => {
  renderRoute("/providers", (_req, url) => {
    if (url.pathname === "/api/providers") {
      return Response.json({ items: [local, { ...local, name: "untested", status: "unknown" }], total: 2 });
    }
    if (url.pathname === "/api/accounts") return Response.json({ items: [], total: 0 });
  });
  expect(within(await screen.findByRole("article", { name: "local" })).getByText("Healthy")).toBeInTheDocument();
  expect(within(screen.getByRole("article", { name: "untested" })).getByText("Not tested")).toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: /Status/ }));
  for (const name of ["Healthy", "Degraded", "Down", "Not tested"]) {
    expect(await screen.findByRole("option", { name })).toBeInTheDocument();
  }
});

function pagedProviders(count: number) {
  return (_req: Request, url: URL) => {
    if (url.pathname === "/api/accounts") return Response.json({ items: [], total: 0 });
    if (url.pathname !== "/api/providers") return;
    const offset = Number(url.searchParams.get("offset") ?? 0);
    const limit = Number(url.searchParams.get("limit") ?? 50);
    const items = Array.from({ length: count }, (_, i) => ({ ...local, name: `upstream-${i + 1}` }));
    return Response.json({ items: items.slice(offset, offset + limit), total: count });
  };
}

test("pagination counts configured providers, not subscription connection cards", async () => {
  renderRoute("/providers", pagedProviders(3));
  expect(await screen.findByText("1–3 of 3")).toBeInTheDocument();
  expect(await screen.findByRole("heading", { name: "Subscriptions to connect" })).toBeInTheDocument();
});

test("the providers list requests the page beyond the old cap", async () => {
  const { requests } = renderRoute("/providers?page=9", pagedProviders(203));
  expect(await screen.findByRole("article", { name: "upstream-203" })).toBeInTheDocument();
  expect(screen.getByText("201–203 of 203")).toBeInTheDocument();
  const page = requests.map((r) => new URL(r.url)).find((u) => u.pathname === "/api/providers");
  expect(Object.fromEntries(page!.searchParams)).toMatchObject({ limit: "25", offset: "200" });
});

test("the command menu debounces server search and finds the 250th key", async () => {
  const searches: string[] = [];
  renderRoute("/providers", (req, url) => {
    if (url.pathname === "/api/keys") {
      const q = url.searchParams.get("q");
      if (q) searches.push(q);
      const items = q === "Client 250" ? [{ id: "key-250", name: "Client 250", prefix: "sk" }] : [];
      return Response.json({ items, total: items.length });
    }
    return (
      pagedProviders(0)(req, url) ??
      (url.pathname === "/api/aliases" ? Response.json({ items: [], total: 0 }) : undefined)
    );
  });
  await screen.findByRole("heading", { name: "Providers" });
  await userEvent.keyboard("{Meta>}k{/Meta}");
  const dialog = await screen.findByRole("dialog", { name: "Search" });
  await userEvent.type(within(dialog).getByPlaceholderText("Jump to a page, provider, alias or key"), "Client 250");
  expect(await within(dialog).findByRole("option", { name: /Client 250/ })).toHaveAttribute(
    "href",
    "/keys?key=key-250",
  );
  expect(searches).toEqual(["Client 250"]);
});

test("surplus detail page shows balance, floor, market read time and last market error", async () => {
  const sp = {
    name: "sp",
    kind: "surplus",
    min_discount: 30,
    zdr: true,
    balance_usd: 12.34,
    key_count: 1,
    status: "ok",
    keys: [{ name: "main" }],
  };
  renderRoute("/providers/sp", (_req, url) => {
    if (url.pathname === "/api/providers/sp") return Response.json(sp);
    if (url.pathname === "/api/providers/sp/market")
      return Response.json({
        fetched_at: new Date().toISOString(),
        error: "market upstream 503",
        models: [],
      });
  });
  expect(await screen.findByText("$12.34")).toBeInTheDocument();
  expect(screen.getByText("30 % off or better")).toBeInTheDocument();
  expect(screen.getByText("On")).toBeInTheDocument();
  expect(await screen.findByText("market upstream 503")).toBeInTheDocument();
});

test("saving an API-key provider with least-used sends key_strategy in PUT /api/providers/<name>", async () => {
  let stored = {
    ...local,
    key_strategy: "random",
    keys: [{ name: "main", state: "active", served_24h: 0, failures_24h: 0 }],
  };
  const { requests } = renderRoute("/providers/local", async (req, url) => {
    if (url.pathname === "/api/providers/local" && req.method === "GET") return Response.json(stored);
    if (url.pathname === "/api/providers/local" && req.method === "PUT") {
      stored = { ...stored, ...(await req.json()) };
      return Response.json(stored);
    }
  });
  await userEvent.click(await screen.findByRole("button", { name: "Edit" }));
  expect(await screen.findByRole("heading", { name: "Edit local" })).toBeInTheDocument();

  await userEvent.click(screen.getByRole("button", { name: /Strategy/ }));
  await userEvent.click(await screen.findByRole("option", { name: /Least used/ }));
  await userEvent.click(screen.getByRole("button", { name: "Save" }));

  await waitFor(() => expect(requests.some((r) => r.method === "PUT")).toBe(true));
  const put = requests.find((r) => r.method === "PUT")!;
  expect(new URL(put.url).pathname).toBe("/api/providers/local");
  expect(await put.json()).toMatchObject({ key_strategy: "least-used" });
});

test("the detail page shows key strategy in the spec sheet and re-enables a disabled key", async () => {
  let twoState = "disabled";
  const { requests } = renderRoute("/providers/local", (req, url) => {
    if (url.pathname === "/api/providers/local/keys/two/enable" && req.method === "POST") {
      twoState = "active";
      return Response.json({
        ...local,
        key_strategy: "priority",
        key_count: 2,
        keys: [
          { name: "one", state: "active", priority: 1, served_24h: 4, failures_24h: 0 },
          { name: "two", state: twoState, priority: 5, served_24h: 0, failures_24h: 1 },
        ],
      });
    }
    if (url.pathname === "/api/providers/local" && req.method === "GET") {
      return Response.json({
        ...local,
        key_strategy: "priority",
        key_count: 2,
        keys: [
          { name: "one", state: "active", priority: 1, served_24h: 4, failures_24h: 0 },
          {
            name: "two",
            state: twoState,
            disabled_reason: twoState === "disabled" ? "401 credential rejected" : undefined,
            priority: 5,
            served_24h: 0,
            failures_24h: 1,
          },
        ],
      });
    }
  });
  expect(await screen.findByText("Key strategy")).toBeInTheDocument();
  expect(screen.getByText("Key strategy").closest("div")).toHaveTextContent("Priority");
  const row = screen.getByRole("row", { name: "two" });
  await userEvent.click(within(row).getByRole("button", { name: "Re-enable" }));
  await waitFor(() =>
    expect(
      requests.some((r) => r.method === "POST" && new URL(r.url).pathname === "/api/providers/local/keys/two/enable"),
    ).toBe(true),
  );
  expect(await within(screen.getByRole("row", { name: "two" })).findByText("Active")).toBeInTheDocument();
});

test("the providers list queries last-hour provider stats and shows traffic on configured and connected subscription cards", async () => {
  const started = Date.now();
  const { requests } = renderRoute("/providers", (_req, url) => {
    if (url.pathname === "/api/providers") return Response.json({ items: [local], total: 1 });
    if (url.pathname === "/api/accounts") {
      const provider = url.searchParams.get("provider");
      return Response.json({ items: [], total: provider === "codex" ? 2 : 0 });
    }
    if (url.pathname === "/api/stats") {
      return Response.json({
        from: "",
        to: "",
        series: [],
        groups: [
          {
            name: "local",
            summary: {
              requests: 25,
              errors: 1,
              error_rate: 0.04,
              latency_p50_ms: 80,
              latency_p95_ms: 210,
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
          },
          {
            name: "codex",
            summary: {
              requests: 10,
              errors: 0,
              error_rate: 0,
              latency_p50_ms: 100,
              latency_p95_ms: 500,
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
          },
        ],
      });
    }
  });

  const localCard = await screen.findByRole("article", { name: "local" });
  expect(await within(localCard).findByText("25 req")).toBeInTheDocument();
  expect(within(localCard).getByText("4.0% err")).toBeInTheDocument();
  expect(within(localCard).getByText("p95 210ms")).toBeInTheDocument();

  const codexCard = screen.getByRole("article", { name: "Codex" });
  expect(within(codexCard).getByText("10 req")).toBeInTheDocument();
  expect(within(codexCard).getByText("0.0% err")).toBeInTheDocument();
  expect(within(codexCard).getByText("p95 500ms")).toBeInTheDocument();

  const statsReqs = requests.map((r) => new URL(r.url)).filter((u) => u.pathname === "/api/stats");
  expect(statsReqs).toHaveLength(1);
  expect(statsReqs[0]!.searchParams.get("group_by")).toBe("provider");
  expect(statsReqs[0]!.searchParams.get("groups_only")).toBe("true");
  const from = Date.parse(statsReqs[0]!.searchParams.get("from")!);
  expect(from).toBeGreaterThanOrEqual(started - 3_600_000);
  expect(from).toBeLessThanOrEqual(Date.now() - 3_600_000);
});

test("the detail page shows provider models under traffic", async () => {
  renderRoute("/providers/local", (_req, url) => {
    if (url.pathname === "/api/providers/local") return Response.json(local);
    if (url.pathname === "/api/providers/local/models")
      return Response.json({ models: ["local/llama-3", "local/qwen-2.5"] });
    if (url.pathname === "/api/stats")
      return Response.json({
        from: "",
        to: "",
        series: [],
        groups: [],
        summary: {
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
        },
      });
  });

  expect(await screen.findByText("local/llama-3")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Copy local/llama-3" })).toBeInTheDocument();
  expect(screen.getByText("local/qwen-2.5")).toBeInTheDocument();
});
