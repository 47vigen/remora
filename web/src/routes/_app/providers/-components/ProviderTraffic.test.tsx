import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";

import { client } from "../../../../client/client.gen";
import { ProviderTraffic } from "./ProviderTraffic";

afterEach(() => client.setConfig({ baseUrl: "", fetch: undefined }));

test("shows the API timeout for provider traffic", async () => {
  const message = "The request log took too long to answer; try a shorter range.";
  client.setConfig({
    baseUrl: "http://localhost",
    fetch: async () =>
      Response.json({ error: { type: "api_error", code: "engine_timeout", message } }, { status: 504 }),
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <ProviderTraffic name="example" />
    </QueryClientProvider>,
  );
  expect(await screen.findByRole("alert")).toHaveTextContent(message);
});

test("shows actual, list-price, and saved cost for the provider", async () => {
  client.setConfig({
    baseUrl: "http://localhost",
    fetch: async () =>
      Response.json({
        from: "",
        to: "",
        series: [],
        groups: [],
        summary: {
          requests: 40,
          errors: 2,
          error_rate: 0.05,
          latency_p50_ms: 120,
          latency_p95_ms: 480,
          prompt_tokens: 1000,
          completion_tokens: 500,
          total_tokens: 1500,
          cost_usd: 1.5,
          actual_cost_usd: 1.5,
          equivalent_cost_usd: 4,
          saving_usd: 2.5,
          fees_usd: 0,
          unpriced: { actual: 0, equivalent: 0 },
        },
      }),
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <ProviderTraffic name="example" />
    </QueryClientProvider>,
  );
  expect(await screen.findByText("Actual")).toBeInTheDocument();
  expect(screen.getByText("$1.50")).toBeInTheDocument();
  expect(screen.getByText("At list price")).toBeInTheDocument();
  expect(screen.getByText("$4.00")).toBeInTheDocument();
  expect(screen.getByText("Saved")).toBeInTheDocument();
  expect(screen.getByText("$2.50")).toBeInTheDocument();
});
