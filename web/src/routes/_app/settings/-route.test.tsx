import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { client } from "../../../client/client.gen";
import { describeRequest, renderRoute } from "../../../test/render-route";

afterEach(() => client.setConfig({ baseUrl: "", fetch: undefined }));

const token = { id: "t1", name: "ci", prefix: "rt-ab", created_at: "2026-10-14T09:00:00Z" };

test("the password section sends current and new", async () => {
  const { requests } = renderRoute("/settings", (req, url) => {
    if (url.pathname === "/api/settings/password" && req.method === "PUT") return new Response(null, { status: 204 });
  });
  await userEvent.type(await screen.findByLabelText("Current password"), "old-password");
  await userEvent.type(screen.getByLabelText("New password"), "a-long-new-password");
  await userEvent.type(screen.getByLabelText("Confirm new password"), "a-long-new-password");
  await userEvent.click(screen.getByRole("button", { name: "Change password" }));
  expect(await screen.findByText("Password changed.")).toBeInTheDocument();
  const put = requests.find((r) => r.method === "PUT")!;
  expect(await put.json()).toEqual({ current: "old-password", new: "a-long-new-password" });
});

test("a created token's value is shown once and kept nowhere else", async () => {
  const { queryClient, requests } = renderRoute("/settings", async (req, url) => {
    if (url.pathname === "/api/settings/tokens" && req.method === "GET")
      return Response.json({ items: [token], total: 1 });
    if (url.pathname === "/api/settings/tokens" && req.method === "POST")
      return Response.json(
        { ...token, id: "t2", ...((await req.json()) as object), value: "rt-secret-456" },
        { status: 201 },
      );
  });
  expect(await screen.findByText("rt-ab…")).toBeInTheDocument();
  expect(requests.map(describeRequest)).toContain("GET /api/settings/tokens?limit=25&offset=0");
  await userEvent.click(screen.getByRole("button", { name: "New token" }));
  const dialog = await screen.findByRole("dialog");
  await userEvent.type(within(dialog).getByRole("textbox", { name: "Name" }), "deploy");
  await userEvent.click(within(dialog).getByRole("button", { name: "Create token" }));
  expect(await screen.findByDisplayValue("rt-secret-456")).toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Done" }));
  await waitFor(() => expect(document.body.innerHTML).not.toContain("rt-secret-456"));
  const post = requests.find((r) => r.method === "POST" && new URL(r.url).pathname === "/api/settings/tokens")!;
  expect(await post.json()).toEqual({ name: "deploy", scope: "admin" });
  const cached = [
    ...queryClient
      .getQueryCache()
      .getAll()
      .map((q) => q.state.data),
    ...queryClient
      .getMutationCache()
      .getAll()
      .map((m) => m.state.data),
  ];
  expect(JSON.stringify(cached)).not.toContain("rt-secret-456");
});

test("token creation sends the selected scope and local expiry as an ISO timestamp", async () => {
  const { requests } = renderRoute("/settings", async (req, url) => {
    if (url.pathname !== "/api/settings/tokens") return;
    if (req.method === "POST")
      return Response.json({ ...token, ...((await req.json()) as object), value: "rt-secret-456" }, { status: 201 });
    return Response.json({ items: [token], total: 1 });
  });
  await screen.findByText("rt-ab…");
  await userEvent.click(screen.getByRole("button", { name: "New token" }));
  const dialog = within(await screen.findByRole("dialog"));
  await userEvent.type(dialog.getByRole("textbox", { name: "Name" }), "monitor");
  await userEvent.click(dialog.getByRole("button", { name: /Scope/ }));
  await userEvent.click(await screen.findByRole("option", { name: "Read" }));
  const expiry = "2099-10-14T17:15";
  fireEvent.change(dialog.getByLabelText("Expiry"), { target: { value: expiry } });
  await userEvent.click(dialog.getByRole("button", { name: "Create token" }));
  expect(await screen.findByRole("dialog", { name: "Token created" })).toBeInTheDocument();
  const post = requests.find((r) => r.method === "POST" && new URL(r.url).pathname === "/api/settings/tokens")!;
  expect(await post.json()).toEqual({ name: "monitor", scope: "read", expires_at: new Date(expiry).toISOString() });
});

test("the audit log renders writes, pages, and filters by exact operation", async () => {
  const { requests } = renderRoute("/settings", (_req, url) => {
    if (url.pathname !== "/api/audit") return;
    const operation = url.searchParams.get("operation");
    const first = url.searchParams.get("offset") === "0";
    const entry = { id: 26, at: "2026-10-14T09:00:00Z", operation_id: "updateAccount", diff: { enabled: false } };
    return Response.json({
      total: operation ? 1 : 26,
      items:
        first && !operation
          ? [{ ...entry, principal: "token", token_name: "deploy" }]
          : [{ ...entry, id: 1, principal: "session", operation_id: "createAlias", diff: { name: "fast" } }],
    });
  });
  const audit = within(await screen.findByRole("region", { name: "Audit" }));
  const write = await audit.findByRole("row", { name: /deploy.*updateAccount/ });
  expect(within(write).getByText(/"enabled": false/)).toBeInTheDocument();
  expect(write.querySelector("time")).toHaveAttribute("datetime", "2026-10-14T09:00:00Z");
  await userEvent.click(audit.getByLabelText("Next"));
  expect(await audit.findByRole("row", { name: /Session.*createAlias/ })).toBeInTheDocument();
  expect(requests.map(describeRequest)).toContain("GET /api/audit?limit=25&offset=25");
  await userEvent.type(audit.getByRole("searchbox", { name: "Filter by operation ID" }), "createAlias");
  await waitFor(() =>
    expect(requests.map(describeRequest)).toContain("GET /api/audit?limit=25&offset=0&operation=createAlias"),
  );
  expect(await audit.findByText("1–1 of 1")).toBeInTheDocument();
});

test("import reviews the dry run, then applies the same document", async () => {
  const yaml = "aliases:\n  - name: fast\n";
  const { requests } = renderRoute("/settings", (_req, url) => {
    if (url.pathname === "/api/config/plan")
      return Response.json({
        changes: [
          { op: "create", kind: "alias", name: "fast", fields: [] },
          { op: "delete", kind: "key", name: "old", fields: [] },
        ],
      });
    if (url.pathname === "/api/config/apply") return Response.json({ changes: [] });
  });
  await screen.findByRole("button", { name: "Import" });
  const input = document.querySelector<HTMLInputElement>('input[type="file"]')!;
  await userEvent.upload(input, new File([yaml], "remora.yaml", { type: "application/yaml" }));
  const pre = await screen.findByText((_, el) => el?.tagName === "PRE");
  expect(pre.textContent).toBe("+ alias fast\n- key old");
  await userEvent.click(screen.getByRole("button", { name: "Apply" }));
  expect(await screen.findByText("The configuration was applied.")).toBeInTheDocument();
  const sent = requests.filter((r) => r.url.includes("/api/config/"));
  expect(sent.map(describeRequest)).toEqual(["POST /api/config/plan", "POST /api/config/apply"]);
  for (const r of sent) expect(await r.json()).toEqual({ document: yaml, prune: true });
});

async function importFile(yaml: string) {
  await screen.findByRole("button", { name: "Import" });
  const input = document.querySelector<HTMLInputElement>('input[type="file"]')!;
  await userEvent.upload(input, new File([yaml], "remora.yaml", { type: "application/yaml" }));
  await screen.findByText((_, el) => el?.tagName === "PRE");
  await userEvent.click(screen.getByRole("button", { name: "Apply" }));
}

const planned = () => Response.json({ changes: [{ op: "create", kind: "key", name: "gen", fields: [] }] });

test("apply shows each generated key value once and keeps it out of the caches", async () => {
  const { queryClient } = renderRoute("/settings", (_req, url) => {
    if (url.pathname === "/api/config/plan") return planned();
    if (url.pathname === "/api/config/apply")
      return Response.json({
        changes: [
          { op: "create", kind: "key", name: "gen", fields: [], value: "rk-generated-1" },
          { op: "create", kind: "key", name: "gen2", fields: [], value: "rk-generated-2" },
        ],
      });
  });
  await importFile("keys:\n  - name: gen\n");
  expect(await screen.findByDisplayValue("rk-generated-1")).toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Done" }));
  expect(await screen.findByDisplayValue("rk-generated-2")).toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Done" }));
  await waitFor(() => expect(document.body.innerHTML).not.toContain("rk-generated"));
  const cached = queryClient
    .getMutationCache()
    .getAll()
    .map((m) => [m.state.data, m.state.error]);
  expect(JSON.stringify(cached)).not.toContain("rk-generated");
});

test("a partly failed apply shows committed key values and refetches", async () => {
  const { queryClient } = renderRoute("/settings", (_req, url) => {
    if (url.pathname === "/api/config/plan") return planned();
    if (url.pathname === "/api/config/apply")
      return Response.json(
        {
          error: {
            message: "alias fast: unknown member",
            type: "invalid_request_error",
            code: "invalid_config",
            applied: [{ op: "create", kind: "key", name: "gen", fields: [], value: "rk-generated-3" }],
          },
        },
        { status: 400 },
      );
  });
  const invalidate = vi.spyOn(queryClient, "invalidateQueries");
  await importFile("keys:\n  - name: gen\n");
  expect(await screen.findByDisplayValue("rk-generated-3")).toBeInTheDocument();
  expect(invalidate).toHaveBeenCalled();
  await userEvent.click(screen.getByRole("button", { name: "Done" }));
  expect(await screen.findByText("alias fast: unknown member")).toBeInTheDocument();
  expect(document.body.innerHTML).not.toContain("rk-generated-3");
});

test("export downloads the YAML text", async () => {
  const createObjectURL = vi.fn<(b: Blob) => string>(() => "blob:x");
  URL.createObjectURL = createObjectURL;
  URL.revokeObjectURL = () => {};
  const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  renderRoute("/settings", (_req, url) => {
    if (url.pathname === "/api/config/export")
      return new Response("providers: []\n", { headers: { "Content-Type": "application/yaml" } });
  });
  await userEvent.click(await screen.findByRole("button", { name: "Export" }));
  await waitFor(() => expect(click).toHaveBeenCalled());
  expect(await createObjectURL.mock.calls[0]![0].text()).toBe("providers: []\n");
  click.mockRestore();
});

test("about lists versions and credits", async () => {
  renderRoute("/settings", (_req, url) => {
    if (url.pathname === "/api/system/version")
      return Response.json({ remora: "0.1.0", engines: [{ name: "router", version: "v1" }] });
  });
  expect(await screen.findByText("router")).toBeInTheDocument();
  expect(screen.getByText(/Apache-2\.0/)).toBeInTheDocument();
});

test("the page is one column of titled sections with an in-page nav", async () => {
  renderRoute("/settings", () => undefined);
  const nav = await screen.findByRole("navigation", { name: "Settings sections" });
  const links = within(nav).getAllByRole("link");
  expect(links.map((a) => a.getAttribute("href"))).toEqual([
    "#password",
    "#tokens",
    "#billing",
    "#audit",
    "#backup",
    "#about",
  ]);
  for (const name of ["Password", "API tokens", "Billing", "Audit", "Import / export", "About"])
    expect(screen.getByRole("region", { name })).toBeInTheDocument();
});

test("the billing section loads billing items, overrides, and history", async () => {
  renderRoute("/settings", (_req, url) => {
    if (url.pathname === "/api/billing") {
      return Response.json({
        items: [{ provider: "up-a", mode: "metered", default: true, monthly_fee_usd: null }],
        history: [
          {
            month: "2026-11",
            provider: "up-a",
            actual_cost_usd: 1.5,
            equivalent_cost_usd: 3,
            saving_usd: 1.5,
            unpriced: { actual: 0, equivalent: 0 },
          },
        ],
      });
    }
    if (url.pathname === "/api/price-overrides") {
      return Response.json({ items: [{ provider: "up-a", model: "m1", price_as: "openai/gpt-x1" }] });
    }
  });
  const billing = within(await screen.findByRole("region", { name: "Billing" }));
  expect(await billing.findByText("2026-11")).toBeInTheDocument();
  expect(billing.getByText("Per-request cost; subscription fees not included")).toBeInTheDocument();
  expect(billing.getByDisplayValue("openai/gpt-x1")).toBeInTheDocument();
});
