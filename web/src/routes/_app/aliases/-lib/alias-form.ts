import type { Alias, AliasKind, AliasStrategy, ChainTarget, CostMix, MarketModel } from "../../../../client";

/** The shared alias kinds, in the order the editor offers them. */
export const ALIAS_KINDS = ["chat", "embeddings", "transcription", "decisions"] as const satisfies readonly AliasKind[];

/** The routing strategies, in the order the editor offers them, each with its meaning for an alias. */
export const ALIAS_STRATEGIES: { id: AliasStrategy; label: string; description: string }[] = [
  { id: "priority", label: "Priority", description: "Try members in order." },
  { id: "fill-first", label: "Fill first", description: "Same as priority for an alias." },
  { id: "round-robin", label: "Round robin", description: "Members take turns." },
  { id: "random", label: "Random", description: "A random member goes first." },
  {
    id: "p2c",
    label: "Power of two",
    description: "Two random members; the one with fewer requests in the last minute goes first.",
  },
  {
    id: "least-used",
    label: "Least used",
    description: "The member with the fewest requests in the last minute goes first.",
  },
  {
    id: "cost",
    label: "Cost",
    description: "The cheapest member on the market right now; a conversation stays unless another is 10 % cheaper.",
  },
];

/** Capabilities the editor suggests; any other value may be typed. */
export const CAPABILITY_SUGGESTIONS = ["tools", "structured_outputs", "reasoning", "vision"] as const;

export type AliasDraft = {
  name: string;
  kind: (typeof ALIAS_KINDS)[number];
  members: string[];
  capabilities: string[];
  contextWindow: number | null;
  strategy: AliasStrategy;
  costMix: CostMix | null;
  attemptTimeout: number | null;
};

/** One step of a compiled chain as the preview shows it. */
export type AliasTarget = {
  provider: string;
  model: string;
  cooling: boolean;
  coolingUntil?: string;
  market?: MarketModel;
};

/** Anything that names a provider and, when known, the models it serves (an API provider or an account group). */
export type ModelSource = { name: string; models?: readonly string[] };

export const EMPTY_DRAFT: AliasDraft = {
  name: "",
  kind: "chat",
  members: [],
  capabilities: [],
  contextWindow: null,
  strategy: "priority",
  costMix: null,
  attemptTimeout: null,
};

/** Returns one message per invalid field; an empty object means the draft can be saved. */
export function validateAliasDraft(d: AliasDraft): Partial<Record<keyof AliasDraft, string>> {
  const errors: Partial<Record<keyof AliasDraft, string>> = {};
  const name = d.name.trim();
  if (name === "") errors.name = "Enter a name.";
  else if (!/^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$/.test(name))
    errors.name = "Use letters, digits and . _ : / -, up to 128 characters.";

  if (d.members.length === 0) errors.members = "Add at least one member.";
  else if (d.members.includes(name)) errors.members = "An alias cannot contain itself.";
  else {
    const seen = new Set<string>();
    for (const m of d.members) {
      if (seen.has(m)) {
        errors.members = `“${m}” is listed twice.`;
        break;
      }
      seen.add(m);
    }
  }

  if (d.contextWindow !== null && !(Number.isInteger(d.contextWindow) && d.contextWindow > 0))
    errors.contextWindow = "Use a whole number above 0, or leave it empty.";
  if (
    d.kind !== "transcription" &&
    d.attemptTimeout !== null &&
    !(Number.isInteger(d.attemptTimeout) && d.attemptTimeout > 0 && d.attemptTimeout <= 300)
  )
    errors.attemptTimeout = "Use whole seconds from 1 to 300, or leave it empty.";
  if (d.strategy === "cost" && d.costMix !== null) {
    const { in: input, out, cache } = d.costMix;
    if (![input, out, cache].every((v) => Number.isFinite(v) && v >= 0) || input + out + cache <= 0)
      errors.costMix = "Shares must be 0 or more and add up to more than 0.";
  }
  return errors;
}

/** A reference with a "/" is a provider model; anything else names another alias. */
export function memberKind(ref: string): "alias" | "model" {
  return ref.includes("/") ? "model" : "alias";
}

/**
 * Splits a member ref "<provider>/<model>(<level>)" into the ref without its thinking suffix and the level, for
 * display only; the server validates.
 */
export function thinkingOf(ref: string): { base: string; level?: string } {
  const open = ref.lastIndexOf("(");
  if (open < 0 || !ref.endsWith(")") || memberKind(ref) === "alias") return { base: ref };
  return { base: ref.slice(0, open), level: ref.slice(open + 1, -1) };
}

/** The members the add box offers: other aliases, and every known provider model, without duplicates. */
export function memberOptions(
  aliases: string[],
  providers: readonly ModelSource[],
  self: string,
): { aliases: string[]; models: string[] } {
  const models = new Set<string>();
  for (const p of providers)
    for (const m of p.models ?? []) models.add(m.startsWith(`${p.name}/`) ? m : `${p.name}/${m}`);
  return { aliases: aliases.filter((a) => a !== self), models: [...models] };
}

export function draftFromAlias(a: Alias): AliasDraft {
  return {
    name: a.name,
    kind: a.kind,
    members: [...a.members],
    capabilities: [...a.capabilities],
    contextWindow: a.context_window ?? null,
    strategy: a.strategy ?? "priority",
    costMix: a.strategy === "cost" && a.cost_mix ? { ...a.cost_mix } : null,
    attemptTimeout: a.attempt_timeout_seconds ?? null,
  };
}

export function aliasFromDraft(d: AliasDraft): Alias {
  const alias: Alias = {
    name: d.name.trim(),
    kind: d.kind,
    members: d.members,
    capabilities: d.capabilities,
    strategy: d.strategy,
  };
  if (d.contextWindow !== null) alias.context_window = d.contextWindow;
  if (d.strategy === "cost") alias.cost_mix = d.costMix ? { ...d.costMix } : null;
  if (d.kind !== "transcription" && d.attemptTimeout !== null) alias.attempt_timeout_seconds = d.attemptTimeout;
  return alias;
}

export function toAliasTargets(targets: readonly ChainTarget[]): AliasTarget[] {
  return targets.map((t) => ({
    provider: t.provider,
    model: t.model,
    cooling: Boolean(t.cooling_until),
    ...(t.cooling_until ? { coolingUntil: t.cooling_until } : {}),
    ...(t.market ? { market: t.market } : {}),
  }));
}

/**
 * Checks whether a member ref is cooling directly or via a provider-wide `<provider>/*` cooldown.
 */
export function coolingStatus(ref: string, cooling: ReadonlySet<string>): "provider" | "member" | false {
  const { base } = thinkingOf(ref);
  const slash = base.indexOf("/");
  if (slash > 0 && cooling.has(`${base.slice(0, slash)}/*`)) return "provider";
  if (cooling.has(ref) || cooling.has(base)) return "member";
  return false;
}

/** One row of the fallback pipeline: a member, or a member of a nested alias, at its nesting depth. */
export type ChainNode = {
  ref: string;
  depth: number;
  kind: "alias" | "model";
  /** A model's place in the order requests try them. */
  position?: number;
  coolingUntil?: string;
  /** The first model that is not cooling: where a request lands now. */
  serving?: boolean;
  /** An alias that is not in the loaded list, or one that contains itself. */
  problem?: "unknown" | "cycle";
  market?: MarketModel;
};

/** Expands members depth-first through nested aliases, in the order a request walks them. */
export function chainNodes(
  members: readonly string[],
  aliasMembers: ReadonlyMap<string, readonly string[]>,
  coolingUntil: ReadonlyMap<string, string>,
  self: string,
  marketByRef?: ReadonlyMap<string, MarketModel>,
): ChainNode[] {
  const nodes: ChainNode[] = [];
  let position = 0;
  let served = false;
  const walk = (refs: readonly string[], depth: number, path: ReadonlySet<string>) => {
    for (const ref of refs) {
      if (memberKind(ref) === "model") {
        const slash = ref.indexOf("/");
        const until = coolingUntil.get(ref) ?? (slash > 0 ? coolingUntil.get(`${ref.slice(0, slash)}/*`) : undefined);
        const serving = !served && until === undefined;
        served ||= serving;
        const market = marketByRef?.get(ref);
        nodes.push({
          ref,
          depth,
          kind: "model",
          position: ++position,
          serving,
          ...(until ? { coolingUntil: until } : {}),
          ...(market ? { market } : {}),
        });
        continue;
      }
      const inner = aliasMembers.get(ref);
      if (path.has(ref)) nodes.push({ ref, depth, kind: "alias", problem: "cycle" });
      else if (inner === undefined) nodes.push({ ref, depth, kind: "alias", problem: "unknown" });
      else {
        nodes.push({ ref, depth, kind: "alias" });
        walk(inner, depth + 1, new Set(path).add(ref));
      }
    }
  };
  walk(members, 0, new Set([self]));
  return nodes;
}
