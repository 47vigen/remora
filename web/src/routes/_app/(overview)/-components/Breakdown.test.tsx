import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import "../../../../test/dom-shims";
import { Breakdown } from "./Breakdown";

test("renders Actual, List price, and Saved columns per row", async () => {
  render(
    <Breakdown
      models={[
        {
          name: "up-a/gpt-x1",
          requests: 120,
          errorRate: 0.025,
          totalTokens: 50_000,
          actualCost: 1.5,
          equivalentCost: 4,
          saving: 2.5,
          p95: 800,
        },
      ]}
      providers={[
        {
          name: "up-a",
          requests: 120,
          errorRate: 0.025,
          totalTokens: 50_000,
          actualCost: 0.5,
          equivalentCost: 2,
          saving: 1.5,
          p95: 800,
        },
      ]}
    />,
  );

  expect(screen.getAllByRole("columnheader").map((h) => h.textContent)).toEqual([
    "Model",
    "Requests",
    "Errors",
    "Tokens",
    "Actual",
    "List price",
    "Saved",
    "p95",
  ]);

  const modelRow = screen.getByRole("row", { name: /up-a\/gpt-x1/ });
  expect(within(modelRow).getByText("$1.50")).toBeInTheDocument();
  expect(within(modelRow).getByText("$4.00")).toBeInTheDocument();
  expect(within(modelRow).getByText("$2.50")).toBeInTheDocument();

  await userEvent.click(screen.getByRole("tab", { name: "Providers" }));
  const providerRow = screen.getByRole("row", { name: /up-a/ });
  expect(within(providerRow).getByText("$0.50")).toBeInTheDocument();
  expect(within(providerRow).getByText("$2.00")).toBeInTheDocument();
  expect(within(providerRow).getByText("$1.50")).toBeInTheDocument();
});
