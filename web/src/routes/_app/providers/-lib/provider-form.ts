import type { Provider, ProviderWritable, RoutingStrategy } from "../../../../client/types.gen";
import { isKeyRequiredByProvider } from "../../../../lib/provider-meta";
import { KnownProvidersNames, type ProviderName } from "../../../../lib/providers";

/** The routing strategies for an API-key provider's keys, in the order the editor offers them. */
export const KEY_STRATEGIES: { id: RoutingStrategy; label: string; description: string }[] = [
  { id: "priority", label: "Priority", description: "Highest priority first; equal priorities take turns." },
  { id: "fill-first", label: "Fill first", description: "One key at a time: highest priority, then by name." },
  { id: "round-robin", label: "Round robin", description: "Keys take turns." },
  { id: "random", label: "Random", description: "A random key (the default)." },
  { id: "p2c", label: "Power of two", description: "Two random keys; the less busy one serves." },
  { id: "least-used", label: "Least used", description: "The least busy key." },
];

/** Whether a key strategy reads the keys' priority numbers. */
export function keyUsesPriority(st: RoutingStrategy): boolean {
  return st === "priority" || st === "fill-first";
}

export const DISPLAY_GROUPS = ["api_key", "decisions", "speech", "subscription"] as const;
export type DisplayGroup = (typeof DISPLAY_GROUPS)[number];

export const GROUP_LABELS: Record<DisplayGroup, string> = {
  api_key: "API key",
  decisions: "Decisions",
  speech: "Speech-to-text",
  subscription: "Subscription",
};

export const PROVIDER_KINDS = [
  "builtin",
  "openai-compatible",
  "surplus",
  "typesafe-compatible",
  "soniox",
] as const satisfies readonly Provider["kind"][];

export const KIND_LABELS: Record<Provider["kind"], string> = {
  builtin: "Built-in",
  "openai-compatible": "OpenAI-compatible",
  "typesafe-compatible": "Decisions endpoint",
  soniox: "Speech-to-text",
  surplus: "Surplus",
};

export const PROVIDER_STATUSES = ["ok", "degraded", "down", "unknown"] as const satisfies readonly Provider["status"][];

/** The display group of a provider kind. Subscription is never a provider kind: it is derived from accounts. */
export function displayGroup(kind: Provider["kind"]): Exclude<DisplayGroup, "subscription"> {
  switch (kind) {
    case "builtin":
    case "openai-compatible":
    case "surplus":
      return "api_key";
    case "typesafe-compatible":
      return "decisions";
    case "soniox":
      return "speech";
  }
}

export type ProviderDraft = {
  kind: Provider["kind"];
  /** builtin only */
  type: string;
  name: string;
  baseUrl: string;
  allowPrivateNetwork: boolean;
  minDiscount: number | null;
  zdr: boolean;
  keyStrategy: RoutingStrategy;
  keys: { name: string; value: string; priority: number | null }[];
};

export type DraftErrors = Partial<Record<keyof ProviderDraft, string>>;

/** The name a speech-to-text provider always has. */
export const SPEECH_PROVIDER_NAME = "soniox";

const SLUG = /^[a-z0-9_-]+$/;

export const hasBaseUrl = (kind: Provider["kind"]) => kind === "openai-compatible" || kind === "typesafe-compatible";
export const takesOneKey = (kind: Provider["kind"]) => kind === "typesafe-compatible" || kind === "soniox";

function isKnownType(type: string): type is ProviderName {
  return (KnownProvidersNames as readonly string[]).includes(type);
}

/** A new draft of the given kind, with one empty key row. */
export function emptyDraft(kind: Provider["kind"]): ProviderDraft {
  return {
    kind,
    type: "",
    name: kind === "soniox" ? SPEECH_PROVIDER_NAME : "",
    baseUrl: "",
    allowPrivateNetwork: false,
    minDiscount: null,
    zdr: false,
    keyStrategy: "random",
    keys: [{ name: "default", value: "", priority: null }],
  };
}

/** The draft for editing a stored provider: key names only, because key values are write-only. */
export function fromProvider(p: Provider): ProviderDraft {
  return {
    kind: p.kind,
    type: p.type ?? "",
    name: p.name,
    baseUrl: p.base_url ?? "",
    allowPrivateNetwork: p.allow_private_network ?? false,
    minDiscount: p.min_discount ?? null,
    zdr: p.zdr ?? false,
    keyStrategy: p.key_strategy ?? "random",
    keys: (p.keys ?? []).map((k) => ({ name: k.name, value: "", priority: k.priority ?? null })),
  };
}

function keyRequired(d: ProviderDraft): boolean {
  if (d.kind !== "builtin") return true;
  return isKnownType(d.type) ? isKeyRequiredByProvider[d.type] : true;
}

/** Checks a draft before it is sent. On edit a blank key value keeps the stored one, so no key is required. */
export function validateProviderDraft(d: ProviderDraft, isEdit: boolean): DraftErrors {
  const errors: DraftErrors = {};
  const name = d.name.trim();

  if (d.kind === "builtin" && !isKnownType(d.type)) errors.type = "Choose a provider type.";

  if (name === "") errors.name = "Name is required.";
  else if (!SLUG.test(name)) errors.name = "Use lowercase letters, digits, - and _.";
  else if (d.kind === "builtin" && isKnownType(d.type) && name !== d.type)
    errors.name = "A built-in provider is named after its type.";
  else if (d.kind === "soniox" && name !== SPEECH_PROVIDER_NAME)
    errors.name = `The speech-to-text provider is named ${SPEECH_PROVIDER_NAME}.`;

  if (hasBaseUrl(d.kind)) {
    const url = d.baseUrl.trim();
    if (url === "") errors.baseUrl = "Base URL is required.";
    else {
      let parsed: URL | undefined;
      try {
        parsed = new URL(url);
      } catch {
        parsed = undefined;
      }
      if (!parsed || (parsed.protocol !== "http:" && parsed.protocol !== "https:"))
        errors.baseUrl = "Use an http or https URL.";
    }
  }

  if (d.kind === "surplus" && d.minDiscount !== null) {
    if (!Number.isInteger(d.minDiscount) || d.minDiscount < 0 || d.minDiscount > 100)
      errors.minDiscount = "Use a whole number from 0 to 100, or leave it empty.";
  }

  const filled = d.keys.filter((k) => k.value.trim() !== "");
  if (filled.some((k) => k.name.trim() === "")) errors.keys = "Name every key.";
  else if (takesOneKey(d.kind) && d.keys.filter((k) => k.name.trim() !== "" || k.value.trim() !== "").length > 1)
    errors.keys = "Use one key.";
  else if (!isEdit && filled.length === 0 && keyRequired(d)) errors.keys = "Add at least one key.";
  else if (d.keys.some((k) => k.priority !== null && (!Number.isInteger(k.priority) || k.priority < 0)))
    errors.keys = "Use a whole number 0 or higher for priority, or leave it empty.";

  return errors;
}

function common(d: ProviderDraft): ProviderWritable {
  const body: ProviderWritable = { name: d.name.trim(), kind: d.kind, key_strategy: d.keyStrategy };
  if (d.kind === "builtin") body.type = d.type;
  if (hasBaseUrl(d.kind)) {
    body.base_url = d.baseUrl.trim();
    body.allow_private_network = d.allowPrivateNetwork;
  }
  if (d.kind === "surplus") {
    if (d.minDiscount !== null) body.min_discount = d.minDiscount;
    body.zdr = d.zdr;
  }
  return body;
}

/** The create request: trimmed, blank keys dropped, `type` only for builtin and `base_url` only where it applies. */
export function toCreateBody(d: ProviderDraft): ProviderWritable {
  return {
    ...common(d),
    keys: d.keys
      .filter((k) => k.name.trim() !== "" && k.value.trim() !== "")
      .map((k) => ({ name: k.name.trim(), value: k.value.trim(), priority: k.priority })),
  };
}

/** The update request: a named key with a blank value is sent without a value, so the server keeps the stored one. */
export function toUpdateBody(d: ProviderDraft): ProviderWritable {
  return {
    ...common(d),
    keys: d.keys
      .filter((k) => k.name.trim() !== "")
      .map((k) =>
        k.value.trim() === ""
          ? { name: k.name.trim(), priority: k.priority }
          : { name: k.name.trim(), value: k.value.trim(), priority: k.priority },
      ),
  };
}
