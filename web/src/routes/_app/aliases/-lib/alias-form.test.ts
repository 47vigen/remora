import type { Alias } from "../../../../client";
import {
  ALIAS_STRATEGIES,
  type AliasDraft,
  EMPTY_DRAFT,
  aliasFromDraft,
  chainNodes,
  draftFromAlias,
  memberKind,
  memberOptions,
  type ModelSource,
  toAliasTargets,
  validateAliasDraft,
} from "./alias-form";

const d: AliasDraft = {
  name: "fast",
  kind: "chat",
  members: ["openrouter/x", "free"],
  capabilities: [],
  contextWindow: null,
  strategy: "priority",
  costMix: null,
  attemptTimeout: null,
};

test("valid", () => expect(validateAliasDraft(d)).toEqual({}));
test("name is required", () => expect(validateAliasDraft({ ...d, name: " " }).name).toBe("Enter a name."));
test("name may contain / like the server allows", () =>
  expect(validateAliasDraft({ ...d, name: "honcho/chat" }).name).toBeUndefined());
test("name rejects spaces and other characters", () =>
  expect(validateAliasDraft({ ...d, name: "a b" }).name).toBeDefined());
test("at least one member", () =>
  expect(validateAliasDraft({ ...d, members: [] }).members).toBe("Add at least one member."));
test("no duplicate members", () =>
  expect(validateAliasDraft({ ...d, members: ["free", "free"] }).members).toBe("“free” is listed twice."));
test("an alias cannot contain itself", () =>
  expect(validateAliasDraft({ ...d, members: ["fast"] }).members).toBe("An alias cannot contain itself."));
test("context window is a positive integer or empty", () => {
  expect(validateAliasDraft({ ...d, contextWindow: 0 }).contextWindow).toBeDefined();
  expect(validateAliasDraft({ ...d, contextWindow: 1.5 }).contextWindow).toBeDefined();
  expect(validateAliasDraft({ ...d, contextWindow: 128000 }).contextWindow).toBeUndefined();
});
test("memberKind and memberOptions", () => {
  expect(memberKind("free")).toBe("alias");
  expect(memberKind("antigravity/gemini-3")).toBe("model");
  expect(memberOptions(["fast", "free"], [{ name: "or", models: ["m1"] } as ModelSource], "fast")).toEqual({
    aliases: ["free"],
    models: ["or/m1"],
  });
});
test("memberOptions keeps a model that already carries its provider", () =>
  expect(memberOptions([], [{ name: "ag", models: ["ag/gemini-3"] }], "x").models).toEqual(["ag/gemini-3"]));
test("memberOptions merges sources with the same name and skips duplicates", () => {
  expect(
    memberOptions([], [{ name: "codex", models: ["a", "b"] }, { name: "codex", models: ["b"] }, { name: "or" }], "x"),
  ).toEqual({ aliases: [], models: ["codex/a", "codex/b"] });
});
test("draft and alias convert both ways; an empty context window is left out", () => {
  const alias = aliasFromDraft({ ...d, name: " fast " });
  expect(alias).toEqual({
    name: "fast",
    kind: "chat",
    members: ["openrouter/x", "free"],
    capabilities: [],
    strategy: "priority",
  });
  expect(draftFromAlias({ ...alias, context_window: 8000 })).toEqual({ ...d, contextWindow: 8000 });
});
test("a loaded strategy survives a save", () => {
  const alias: Alias = { name: "fast", kind: "chat", members: ["or/x"], capabilities: [], strategy: "p2c" };
  expect(aliasFromDraft(draftFromAlias(alias))).toEqual(alias);
});
test("a new draft is priority, and a save always sends the strategy", () => {
  expect(EMPTY_DRAFT.strategy).toBe("priority");
  const { strategy: _, ...withoutStrategy } = { name: "x", kind: "chat", members: ["or/x"], capabilities: [] } as Alias;
  expect(aliasFromDraft(draftFromAlias(withoutStrategy)).strategy).toBe("priority");
  expect(ALIAS_STRATEGIES.map((s) => s.id)).toEqual([
    "priority",
    "fill-first",
    "round-robin",
    "random",
    "p2c",
    "least-used",
    "cost",
  ]);
});
test("a loaded cost alias with cost_mix survives a save", () => {
  const alias: Alias = {
    name: "smart",
    kind: "chat",
    members: ["sp/a"],
    capabilities: [],
    strategy: "cost",
    cost_mix: { in: 0.7, out: 0.1, cache: 0.2 },
  };
  expect(aliasFromDraft(draftFromAlias(alias))).toEqual(alias);
});
test("switching from cost to random drops cost_mix", () => {
  const loaded = draftFromAlias({
    name: "smart",
    kind: "chat",
    members: ["sp/a"],
    capabilities: [],
    strategy: "cost",
    cost_mix: { in: 0.7, out: 0.1, cache: 0.2 },
  });
  const saved = aliasFromDraft({ ...loaded, strategy: "random" });
  expect(saved.strategy).toBe("random");
  expect("cost_mix" in saved).toBe(false);
});
test("a cost alias without a pinned mix sends cost_mix: null and validates pinned mixes", () => {
  expect(aliasFromDraft({ ...d, strategy: "cost", costMix: null }).cost_mix).toBeNull();
  expect(validateAliasDraft({ ...d, strategy: "cost", costMix: { in: 0, out: 0, cache: 0 } }).costMix).toBeDefined();
  expect(validateAliasDraft({ ...d, strategy: "cost", costMix: { in: -0.1, out: 1, cache: 0 } }).costMix).toBeDefined();
  expect(
    validateAliasDraft({ ...d, strategy: "cost", costMix: { in: 0.7, out: 0.1, cache: 0.2 } }).costMix,
  ).toBeUndefined();
});
test("toAliasTargets marks cooling targets", () => {
  expect(
    toAliasTargets([
      { provider: "or", model: "x" },
      { provider: "cp", model: "y", cooling_until: "2026-10-14T10:30:00Z" },
    ]),
  ).toEqual([
    { provider: "or", model: "x", cooling: false },
    { provider: "cp", model: "y", cooling: true, coolingUntil: "2026-10-14T10:30:00Z" },
  ]);
});

test("chainNodes expands nested aliases, numbers models and marks the first one not cooling", () => {
  const nodes = chainNodes(
    ["or/a", "free", "loop", "ghost"],
    new Map([
      ["free", ["cp/b", "or/c"]],
      ["loop", ["fast"]],
    ]),
    new Map([["or/a", "2026-10-14T10:30:00Z"]]),
    "fast",
  );
  expect(nodes).toEqual([
    { ref: "or/a", depth: 0, kind: "model", position: 1, serving: false, coolingUntil: "2026-10-14T10:30:00Z" },
    { ref: "free", depth: 0, kind: "alias" },
    { ref: "cp/b", depth: 1, kind: "model", position: 2, serving: true },
    { ref: "or/c", depth: 1, kind: "model", position: 3, serving: false },
    { ref: "loop", depth: 0, kind: "alias" },
    { ref: "fast", depth: 1, kind: "alias", problem: "cycle" },
    { ref: "ghost", depth: 0, kind: "alias", problem: "unknown" },
  ]);
});

test("toAliasTargets keeps market and chainNodes matches provider/* cooling and market", () => {
  const market = {
    model: "m",
    input: 0.9,
    output: 1.8,
    cache_read: null,
    cache_write: null,
    direct_input: 1,
    direct_output: 2,
    direct_cache_read: null,
    direct_cache_write: null,
    healthy_sellers: 3,
    discount_pct: 10,
    trend: null,
  };
  const targets = toAliasTargets([{ provider: "sp", model: "m", market }]);
  expect(targets).toEqual([{ provider: "sp", model: "m", cooling: false, market }]);

  const nodes = chainNodes(
    ["sp/m"],
    new Map(),
    new Map([["sp/*", "2026-12-03T12:00:00Z"]]),
    "fast",
    new Map([["sp/m", market]]),
  );
  expect(nodes).toEqual([
    { ref: "sp/m", depth: 0, kind: "model", position: 1, serving: false, coolingUntil: "2026-12-03T12:00:00Z", market },
  ]);
});
test("time per member is 1 to 300 whole seconds, and never sent for transcription", () => {
  for (const bad of [0, 1.5, 301])
    expect(validateAliasDraft({ ...d, attemptTimeout: bad }).attemptTimeout).toBeDefined();
  expect(validateAliasDraft({ ...d, attemptTimeout: 30 })).toEqual({});
  const alias = aliasFromDraft({ ...d, attemptTimeout: 30 });
  expect(alias.attempt_timeout_seconds).toBe(30);
  expect(draftFromAlias(alias).attemptTimeout).toBe(30);
  expect(aliasFromDraft({ ...d, kind: "transcription", attemptTimeout: 30 })).not.toHaveProperty(
    "attempt_timeout_seconds",
  );
});
