import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { MemberList } from "./MemberList";

// User-event interaction with React Aria is slow on a loaded machine; the default 5 s is too tight.
vi.setConfig({ testTimeout: 30_000 });

test("keyboard reorder moves a member down", async () => {
  const onReorder = vi.fn<(next: string[]) => void>();
  const user = userEvent.setup();
  render(<MemberList members={["a/1", "b/2"]} cooling={new Set()} onReorder={onReorder} onRemove={() => {}} />);
  await user.tab(); // focuses the first member
  await user.keyboard("{Enter}"); // picks it up; the first drop target is "between a/1 and b/2"
  await waitFor(() => expect(document.activeElement).toHaveAttribute("aria-label", "Insert between a/1 and b/2"));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toHaveAttribute("aria-label", "Insert after b/2");
  await user.keyboard("{Enter}");
  await waitFor(() => expect(onReorder).toHaveBeenCalledWith(["b/2", "a/1"]));
  expect(onReorder).toHaveBeenCalledTimes(1);
});

test("cooling members carry a badge and nested aliases are marked", () => {
  render(<MemberList members={["a/1", "free"]} cooling={new Set(["a/1"])} onReorder={() => {}} onRemove={() => {}} />);
  const [model, alias] = screen.getAllByRole("option");
  expect(within(model!).getByText("cooling")).toBeInTheDocument();
  expect(within(model!).queryByText("alias")).toBeNull();
  expect(within(model!).getByText("1")).toBeInTheDocument();
  expect(within(alias!).getByText("alias")).toBeInTheDocument();
  expect(within(alias!).queryByText("cooling")).toBeNull();
});

test("the remove button reports the member", async () => {
  const onRemove = vi.fn<(ref: string) => void>();
  render(<MemberList members={["a/1", "free"]} cooling={new Set()} onReorder={() => {}} onRemove={onRemove} />);
  await userEvent.click(screen.getByRole("button", { name: "Remove free" }));
  expect(onRemove).toHaveBeenCalledWith("free");
});

test("the move buttons swap a member with its neighbour and stop at the ends", async () => {
  const onReorder = vi.fn<(next: string[]) => void>();
  render(<MemberList members={["a/1", "b/2", "c/3"]} cooling={new Set()} onReorder={onReorder} onRemove={() => {}} />);
  expect(screen.getByRole("button", { name: "Move a/1 up" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Move c/3 down" })).toBeDisabled();
  await userEvent.click(screen.getByRole("button", { name: "Move b/2 up" }));
  expect(onReorder).toHaveBeenLastCalledWith(["b/2", "a/1", "c/3"]);
  await userEvent.click(screen.getByRole("button", { name: "Move b/2 down" }));
  expect(onReorder).toHaveBeenLastCalledWith(["a/1", "c/3", "b/2"]);
});

test("a member's thinking level shows as a chip beside its model", async () => {
  const onRemove = vi.fn<(ref: string) => void>();
  render(
    <MemberList
      members={["antigravity/gemini-3-flash(low)", "antigravity/gemini-3-pro(1024)", "up-a/m1"]}
      cooling={new Set()}
      onReorder={() => {}}
      onRemove={onRemove}
    />,
  );
  const [low, budget, plain] = screen.getAllByRole("option");
  expect(within(low!).getByText("antigravity/gemini-3-flash")).toBeInTheDocument();
  expect(within(low!).getByText("thinking low")).toBeInTheDocument();
  expect(within(budget!).getByText("thinking 1024 tokens")).toBeInTheDocument();
  expect(within(plain!).queryByText(/thinking/)).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Remove antigravity/gemini-3-flash(low)" }));
  expect(onRemove).toHaveBeenCalledWith("antigravity/gemini-3-flash(low)");
});

test("a provider-wide * cooling marks provider/model members with whole provider (no credit)", () => {
  render(
    <MemberList members={["sp/m", "up-a/m"]} cooling={new Set(["sp/*"])} onReorder={() => {}} onRemove={() => {}} />,
  );
  const [sp, up] = screen.getAllByRole("option");
  expect(within(sp!).getByText("whole provider (no credit)")).toBeInTheDocument();
  expect(within(up!).queryByText(/cooling|whole provider/)).toBeNull();
});
