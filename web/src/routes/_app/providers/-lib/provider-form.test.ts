import type { Provider } from "../../../../client/types.gen";
import {
  displayGroup,
  emptyDraft,
  fromProvider,
  KEY_STRATEGIES,
  type ProviderDraft,
  toCreateBody,
  toUpdateBody,
  validateProviderDraft,
} from "./provider-form";

const base: ProviderDraft = {
  kind: "builtin",
  type: "openrouter",
  name: "openrouter",
  baseUrl: "",
  allowPrivateNetwork: false,
  minDiscount: null,
  zdr: false,
  keyStrategy: "random",
  keys: [{ name: "main", value: "k1", priority: null }],
};

test("valid API-key draft", () => expect(validateProviderDraft(base, false)).toEqual({}));

test("name must be a slug, because it becomes the <provider> in <provider>/<model>", () => {
  const oc: ProviderDraft = { ...base, kind: "openai-compatible", type: "", baseUrl: "http://h" };
  expect(validateProviderDraft({ ...oc, name: "Open Router" }, false).name).toBe(
    "Use lowercase letters, digits, - and _.",
  );
  expect(validateProviderDraft({ ...oc, name: "a/b" }, false).name).toBeDefined();
  expect(validateProviderDraft({ ...oc, name: "" }, false).name).toBe("Name is required.");
});

test("openai-compatible needs an http(s) base URL", () => {
  const oc = { ...base, kind: "openai-compatible", type: "", name: "local" } as const;
  expect(validateProviderDraft(oc, false).baseUrl).toBe("Base URL is required.");
  expect(validateProviderDraft({ ...oc, baseUrl: "ftp://x" }, false).baseUrl).toBe("Use an http or https URL.");
  expect(validateProviderDraft({ ...oc, baseUrl: "https://h/v1" }, false).baseUrl).toBeUndefined();
});

test("a key is required on create, optional on edit", () => {
  expect(validateProviderDraft({ ...base, keys: [{ name: "main", value: "", priority: null }] }, false).keys).toBe(
    "Add at least one key.",
  );
  expect(
    validateProviderDraft({ ...base, keys: [{ name: "main", value: "", priority: null }] }, true).keys,
  ).toBeUndefined();
});

test("a provider type that needs no key may have none", () => {
  expect(validateProviderDraft({ ...base, type: "ollama", name: "ollama", keys: [] }, false)).toEqual({});
});

test("every key with a value needs a name", () => {
  expect(validateProviderDraft({ ...base, keys: [{ name: " ", value: "k", priority: null }] }, false).keys).toBe(
    "Name every key.",
  );
});

test("decisions and speech take one key", () => {
  const ts: ProviderDraft = {
    ...base,
    kind: "typesafe-compatible",
    type: "",
    name: "decide",
    baseUrl: "https://h",
    keys: [
      { name: "a", value: "1", priority: null },
      { name: "b", value: "2", priority: null },
    ],
  };
  expect(validateProviderDraft(ts, false).keys).toBe("Use one key.");
});

test("a builtin's name must equal its type", () => {
  expect(validateProviderDraft({ ...base, name: "or" }, false).name).toBeDefined();
  expect(validateProviderDraft({ ...base, type: "" }, false).type).toBe("Choose a provider type.");
});

test("speech-to-text is always named soniox", () => {
  const s: ProviderDraft = { ...base, kind: "soniox", type: "", name: "speech" };
  expect(validateProviderDraft(s, false).name).toBeDefined();
  expect(validateProviderDraft({ ...s, name: "soniox" }, false)).toEqual({});
});

test("displayGroup derives the group from kind", () => {
  expect(
    ["builtin", "openai-compatible", "typesafe-compatible", "soniox"].map((k) => displayGroup(k as Provider["kind"])),
  ).toEqual(["api_key", "api_key", "decisions", "speech"]);
});

test("toCreateBody trims, drops blank keys and sends type only for builtin", () => {
  expect(
    toCreateBody({
      ...base,
      name: " openrouter ",
      keys: [
        { name: "main", value: " k1 ", priority: null },
        { name: "b", value: "", priority: null },
      ],
    }),
  ).toMatchObject({
    name: "openrouter",
    kind: "builtin",
    type: "openrouter",
    key_strategy: "random",
    keys: [{ name: "main", value: "k1", priority: null }],
  });
  const oc = toCreateBody({ ...base, kind: "openai-compatible", type: "x", name: "local", baseUrl: " http://h " });
  expect(oc).not.toHaveProperty("type");
  expect(oc).toMatchObject({ base_url: "http://h", allow_private_network: false });
  expect(toCreateBody(base)).not.toHaveProperty("base_url");
});

test("toUpdateBody keeps a key whose value is blank, so the server keeps the stored value", () => {
  expect(
    toUpdateBody({
      ...base,
      keys: [
        { name: "main", value: "", priority: null },
        { name: "new", value: " k2 ", priority: 3 },
        { name: " ", value: "", priority: null },
      ],
    }).keys,
  ).toEqual([
    { name: "main", priority: null },
    { name: "new", value: "k2", priority: 3 },
  ]);
});

test("fromProvider fills the draft with key names and no values", () => {
  const p: Provider = {
    name: "local",
    kind: "openai-compatible",
    base_url: "http://h",
    key_count: 1,
    status: "ok",
    keys: [{ name: "main" }],
  };
  expect(fromProvider(p)).toEqual({
    kind: "openai-compatible",
    type: "",
    name: "local",
    baseUrl: "http://h",
    allowPrivateNetwork: false,
    minDiscount: null,
    zdr: false,
    keyStrategy: "random",
    keys: [{ name: "main", value: "", priority: null }],
  });
});

test("surplus draft sends no base_url, sends min_discount when set, and omits when empty", () => {
  expect(displayGroup("surplus")).toBe("api_key");
  const sp: ProviderDraft = {
    ...base,
    kind: "surplus",
    type: "",
    name: "sp",
    baseUrl: "https://ignored.example/v1",
    minDiscount: 30,
    zdr: true,
  };
  expect(validateProviderDraft(sp, false)).toEqual({});
  expect(validateProviderDraft({ ...sp, minDiscount: 101 }, false).minDiscount).toBeDefined();
  expect(validateProviderDraft({ ...sp, minDiscount: -1 }, false).minDiscount).toBeDefined();

  const withFloor = toCreateBody(sp);
  expect(withFloor).not.toHaveProperty("base_url");
  expect(withFloor).not.toHaveProperty("allow_private_network");
  expect(withFloor).toMatchObject({ name: "sp", kind: "surplus", min_discount: 30, zdr: true });

  const noFloor = toCreateBody({ ...sp, minDiscount: null, zdr: false });
  expect(noFloor).not.toHaveProperty("base_url");
  expect(noFloor).not.toHaveProperty("min_discount");
  expect(noFloor).toMatchObject({ name: "sp", kind: "surplus", zdr: false });

  expect(
    fromProvider({
      name: "sp",
      kind: "surplus",
      min_discount: 30,
      zdr: true,
      key_count: 1,
      status: "ok",
      keys: [{ name: "main" }],
    }),
  ).toMatchObject({ kind: "surplus", minDiscount: 30, zdr: true });
});

test("a new draft defaults to random", () => {
  expect(emptyDraft("builtin").keyStrategy).toBe("random");
  expect(emptyDraft("openai-compatible").keyStrategy).toBe("random");
  expect(emptyDraft("builtin").keys).toEqual([{ name: "default", value: "", priority: null }]);
});

test("toCreateBody and toUpdateBody always send key_strategy and each key's priority (null when empty)", () => {
  const d: ProviderDraft = {
    ...base,
    keyStrategy: "priority",
    keys: [
      { name: "one", value: "k1", priority: 5 },
      { name: "two", value: "k2", priority: null },
    ],
  };
  expect(toCreateBody(d)).toMatchObject({
    key_strategy: "priority",
    keys: [
      { name: "one", value: "k1", priority: 5 },
      { name: "two", value: "k2", priority: null },
    ],
  });
  expect(toUpdateBody({ ...d, keys: [{ name: "one", value: "", priority: null }] })).toMatchObject({
    key_strategy: "priority",
    keys: [{ name: "one", priority: null }],
  });
});

test("a loaded p2c strategy survives a save", () => {
  const loaded: Provider = {
    name: "local",
    kind: "openai-compatible",
    base_url: "http://h",
    key_strategy: "p2c",
    key_count: 2,
    status: "ok",
    keys: [
      { name: "one", priority: 2 },
      { name: "two", priority: null },
    ],
  };
  const body = toUpdateBody(fromProvider(loaded));
  expect(body.key_strategy).toBe("p2c");
  expect(body.keys).toEqual([
    { name: "one", priority: 2 },
    { name: "two", priority: null },
  ]);
});

test("KEY_STRATEGIES lists all six strategies in order", () => {
  expect(KEY_STRATEGIES.map((s) => s.id)).toEqual([
    "priority",
    "fill-first",
    "round-robin",
    "random",
    "p2c",
    "least-used",
  ]);
});
