import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";

import { emptyDraft, type ProviderDraft } from "../-lib/provider-form";
import { ProviderForm } from "./ProviderForm";

function Harness({
  initial,
  isEdit = false,
  keyHints = [],
}: {
  initial: ProviderDraft;
  isEdit?: boolean;
  keyHints?: string[];
}) {
  const [draft, setDraft] = useState(initial);
  return (
    <ProviderForm
      draft={draft}
      errors={{}}
      isEdit={isEdit}
      keyHints={keyHints}
      isPending={false}
      onChange={setDraft}
      onSubmit={() => {}}
      onCancel={() => {}}
    />
  );
}

test("choosing a kind shows its fields", async () => {
  render(<Harness initial={emptyDraft("builtin")} />);
  expect(screen.getByRole("radiogroup", { name: "Provider type" })).toBeInTheDocument();
  expect(screen.queryByRole("textbox", { name: "Base URL" })).toBeNull();

  await userEvent.click(screen.getByRole("radio", { name: "OpenAI-compatible" }));
  expect(screen.queryByRole("radiogroup", { name: "Provider type" })).toBeNull();
  expect(screen.getByRole("textbox", { name: "Base URL" })).toBeInTheDocument();

  await userEvent.click(screen.getByRole("radio", { name: "Built-in" }));
  expect(screen.getByRole("radiogroup", { name: "Provider type" })).toBeInTheDocument();
  expect(screen.queryByRole("textbox", { name: "Base URL" })).toBeNull();
});

test("in edit mode key hints are shown and a blank key keeps its value", () => {
  render(
    <Harness
      isEdit
      keyHints={["main", "backup"]}
      initial={{
        ...emptyDraft("openai-compatible"),
        name: "local",
        baseUrl: "http://h",
        keys: [{ name: "main", value: "", priority: null }],
      }}
    />,
  );
  expect(screen.getByText(/Stored keys/)).toHaveTextContent("Stored keys: main, backup");
  expect(screen.getByLabelText("Key 1 value")).toHaveAttribute("placeholder", "Leave blank to keep");
  expect(screen.getByRole("textbox", { name: "Name" })).toBeDisabled();
});

test("a builtin's name follows its type", async () => {
  render(<Harness initial={emptyDraft("builtin")} />);
  await userEvent.type(screen.getByRole("searchbox", { name: "Filter provider types" }), "router");
  expect(screen.queryByRole("radio", { name: "OpenAI" })).toBeNull();
  await userEvent.click(screen.getByRole("radio", { name: "OpenRouter" }));
  expect(screen.getByRole("radio", { name: "OpenRouter" })).toBeChecked();
  expect(screen.getByRole("textbox", { name: "Name" })).toHaveValue("openrouter");
});

test("a key value is hidden until revealed", async () => {
  render(<Harness initial={emptyDraft("builtin")} />);
  const value = screen.getByLabelText("Key 1 value");
  expect(value).toHaveAttribute("type", "password");
  await userEvent.click(screen.getByRole("button", { name: "Show key 1 value" }));
  expect(value).toHaveAttribute("type", "text");
});

test("surplus hides base URL and offers minimum discount and zero data retention", async () => {
  let latest: ProviderDraft | undefined;
  function SurplusHarness() {
    const [draft, setDraft] = useState(emptyDraft("builtin"));
    return (
      <ProviderForm
        draft={draft}
        errors={{}}
        isEdit={false}
        keyHints={[]}
        isPending={false}
        onChange={(next) => {
          latest = next;
          setDraft(next);
        }}
        onSubmit={() => {}}
        onCancel={() => {}}
      />
    );
  }
  render(<SurplusHarness />);

  await userEvent.click(screen.getByRole("radio", { name: "Surplus" }));
  expect(screen.queryByRole("textbox", { name: "Base URL" })).toBeNull();
  const discount = screen.getByRole("textbox", { name: "Minimum discount" });
  expect(discount).toBeInTheDocument();
  expect(
    screen.getByText("Requests above this price are refused instead of billed; embeddings are not floored"),
  ).toBeInTheDocument();
  const zdr = screen.getByRole("switch", { name: "Zero data retention" });
  expect(zdr).toBeEnabled();

  await userEvent.type(discount, "30");
  await userEvent.click(zdr);
  expect(latest?.minDiscount).toBe(30);
  expect(latest?.zdr).toBe(true);

  await userEvent.clear(discount);
  await userEvent.tab();
  expect(latest?.minDiscount).toBeNull();
});

test("strategy select describes Busy once, warns when priorities do not apply, and edits key priority", async () => {
  let latest: ProviderDraft | undefined;
  function StrategyHarness() {
    const [draft, setDraft] = useState(emptyDraft("builtin"));
    return (
      <ProviderForm
        draft={draft}
        errors={{}}
        isEdit={false}
        keyHints={[]}
        isPending={false}
        onChange={(next) => {
          latest = next;
          setDraft(next);
        }}
        onSubmit={() => {}}
        onCancel={() => {}}
      />
    );
  }
  render(<StrategyHarness />);

  expect(screen.getByText(/"Busy" means requests started in the last minute/)).toBeInTheDocument();
  expect(screen.getByText(/priorities do not apply/i)).toBeInTheDocument();

  await userEvent.click(screen.getByRole("button", { name: /Strategy/ }));
  await userEvent.click(await screen.findByRole("option", { name: /Priority/ }));
  expect(latest?.keyStrategy).toBe("priority");
  expect(screen.queryByText(/priorities do not apply/i)).toBeNull();

  const prio = screen.getByRole("textbox", { name: "Key 1 priority" });
  await userEvent.type(prio, "5");
  await userEvent.tab();
  expect(latest?.keys[0]?.priority).toBe(5);

  await userEvent.clear(prio);
  await userEvent.tab();
  expect(latest?.keys[0]?.priority).toBeNull();
});
