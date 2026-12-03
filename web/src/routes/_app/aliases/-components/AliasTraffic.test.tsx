import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";

import { client } from "../../../../client/client.gen";
import { AliasTraffic } from "./AliasTraffic";

afterEach(() => client.setConfig({ baseUrl: "", fetch: undefined }));

function statsResponse(overrides: { requests: number; errors: number }) {
  const { requests, errors } = overrides;
  return Response.json({
    from: "",
    to: "",
    series: [],
    groups: [],
    summary: {
      requests,
      errors,
      error_rate: requests > 0 ? errors / requests : 0,
      latency_p50_ms: requests > 0 ? 100 : null,
      latency_p95_ms: requests > 0 ? 320 : null,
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

test("queries last-hour alias stats and shows requests, fallback rate, and logs link", async () => {
  const started = Date.now();
  const requests: URL[] = [];
  client.setConfig({
    baseUrl: "http://localhost",
    fetch: async (input) => {
      const url = new URL((input as Request).url);
      requests.push(url);
      return statsResponse({ requests: 40, errors: 3 });
    },
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <AliasTraffic name="fast/chat" />
    </QueryClientProvider>,
  );

  expect(await screen.findByText("Requests")).toBeInTheDocument();
  expect(screen.getByText("40")).toBeInTheDocument();
  expect(screen.getByText("Fell back")).toBeInTheDocument();
  expect(screen.getByText("7.5%")).toBeInTheDocument();
  expect(screen.getByText(/first member failed/i)).toBeInTheDocument();
  expect(screen.getByRole("link", { name: "View logs" })).toHaveAttribute("href", "/logs?alias=fast%2Fchat");

  expect(requests).toHaveLength(1);
  expect(requests[0]!.searchParams.get("alias")).toBe("fast/chat");
  const from = Date.parse(requests[0]!.searchParams.get("from")!);
  expect(from).toBeGreaterThanOrEqual(started - 3_600_000);
  expect(from).toBeLessThanOrEqual(Date.now() - 3_600_000);
});

test("shows empty message when there are zero requests in the last hour", async () => {
  client.setConfig({
    baseUrl: "http://localhost",
    fetch: async () => statsResponse({ requests: 0, errors: 0 }),
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <AliasTraffic name="fast" />
    </QueryClientProvider>,
  );
  expect(await screen.findByText("No requests in the last hour.")).toBeInTheDocument();
  expect(screen.queryByText("Fell back")).toBeNull();
});

test("shows query error in an alert", async () => {
  const message = "The request log took too long to answer; try a shorter range.";
  client.setConfig({
    baseUrl: "http://localhost",
    fetch: async () =>
      Response.json({ error: { type: "api_error", code: "engine_timeout", message } }, { status: 504 }),
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <AliasTraffic name="fast" />
    </QueryClientProvider>,
  );
  expect(await screen.findByRole("alert")).toHaveTextContent(message);
});
