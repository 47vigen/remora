import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import type { ProviderKey } from "../../../../client/types.gen";
import { ProviderKeysTable } from "./ProviderKeysTable";

const future = new Date(Date.now() + 3_600_000).toISOString();
const recent = new Date(Date.now() - 120_000).toISOString();

const items: ProviderKey[] = [
  {
    id: "k1",
    name: "one",
    priority: 5,
    state: "active",
    served_24h: 12,
    failures_24h: 0,
    last_used_at: recent,
  },
  {
    id: "k2",
    name: "two",
    priority: 1,
    state: "disabled",
    disabled_reason: "401 credential rejected",
    served_24h: 3,
    failures_24h: 1,
  },
  {
    id: "k3",
    name: "three",
    priority: null,
    state: "cooling",
    cooling_until: future,
    served_24h: 8,
    failures_24h: 2,
    last_used_at: recent,
  },
  {
    id: "k4",
    name: "four",
    state: "off",
    served_24h: 0,
    failures_24h: 0,
  },
];

function setup(keys = items) {
  const onEnable = vi.fn<(key: string) => void>();
  render(<ProviderKeysTable items={keys} onEnable={onEnable} />);
  return { onEnable };
}

test("each state renders its badge and cooling shows cooldown end time", () => {
  setup();
  expect(within(screen.getByRole("row", { name: "one" })).getByText("Active")).toBeInTheDocument();
  const two = screen.getByRole("row", { name: "two" });
  expect(within(two).getByText("Disabled")).toBeInTheDocument();
  expect(within(two).getByText("401 credential rejected")).toBeInTheDocument();
  expect(within(screen.getByRole("row", { name: "three" })).getByText(/Cooling until/)).toBeInTheDocument();
  expect(within(screen.getByRole("row", { name: "four" })).getByText("Off")).toBeInTheDocument();
});

test("the Re-enable button shows only when disabled and calls onEnable with the key name", async () => {
  const { onEnable } = setup();
  expect(within(screen.getByRole("row", { name: "one" })).queryByRole("button", { name: "Re-enable" })).toBeNull();
  expect(within(screen.getByRole("row", { name: "three" })).queryByRole("button", { name: "Re-enable" })).toBeNull();
  expect(within(screen.getByRole("row", { name: "four" })).queryByRole("button", { name: "Re-enable" })).toBeNull();

  await userEvent.click(within(screen.getByRole("row", { name: "two" })).getByRole("button", { name: "Re-enable" }));
  expect(onEnable).toHaveBeenCalledTimes(1);
  expect(onEnable).toHaveBeenCalledWith("two");
});

test("each row's accessible name names its key", () => {
  setup();
  for (const key of items) {
    expect(screen.getByRole("row", { name: key.name })).toHaveAccessibleName(key.name);
  }
});

test("a missing last_used_at renders —", () => {
  setup();
  expect(within(screen.getByRole("row", { name: "two" })).getByText("—")).toBeInTheDocument();
  expect(within(screen.getByRole("row", { name: "one" })).getByText(/ago/)).toBeInTheDocument();
});
