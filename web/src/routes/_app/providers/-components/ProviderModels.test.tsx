import { toast } from "@heroui/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { client } from "../../../../client/client.gen";
import { ProviderModels } from "./ProviderModels";

afterEach(() => {
  client.setConfig({ baseUrl: "", fetch: undefined });
  vi.restoreAllMocks();
});

test("lists models with copy buttons that copy the ref and show a toast", async () => {
  const user = userEvent.setup();
  const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue();
  const toastSuccess = vi.spyOn(toast, "success");

  client.setConfig({
    baseUrl: "http://localhost",
    fetch: async () => Response.json({ models: ["openrouter/gpt-4o", "openrouter/claude-3.5"] }),
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <ProviderModels name="openrouter" />
    </QueryClientProvider>,
  );

  expect(await screen.findByText("openrouter/gpt-4o")).toBeInTheDocument();
  expect(screen.getByText("openrouter/claude-3.5")).toBeInTheDocument();

  await user.click(screen.getByRole("button", { name: "Copy openrouter/gpt-4o" }));
  expect(writeText).toHaveBeenCalledWith("openrouter/gpt-4o");
  expect(toastSuccess).toHaveBeenCalledWith("Copied openrouter/gpt-4o");
});

test("shows an empty state when the provider has no known models", async () => {
  client.setConfig({
    baseUrl: "http://localhost",
    fetch: async () => Response.json({ models: [] }),
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <ProviderModels name="openrouter" />
    </QueryClientProvider>,
  );

  expect(await screen.findByText("No models known for this provider yet.")).toBeInTheDocument();
});

test("shows an error state when loading models fails", async () => {
  const message = "Could not load models.";
  client.setConfig({
    baseUrl: "http://localhost",
    fetch: async () => Response.json({ error: { type: "api_error", code: "internal", message } }, { status: 500 }),
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={queryClient}>
      <ProviderModels name="openrouter" />
    </QueryClientProvider>,
  );

  expect(await screen.findByRole("alert")).toHaveTextContent(message);
});
