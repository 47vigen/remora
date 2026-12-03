import type {
  Provider,
  QuotaProvider,
  QuotaWindow,
  StatsGroup,
  StatsPoint,
  StatsSummary,
} from "../../../../client/types.gen";
import { formatCost, formatLatency, formatTimestamp } from "../../../../lib/chart";
import { formatCompactNumber } from "../../../../lib/numbers";

export type Summary = {
  requests: string;
  errorRate: string;
  p50: string;
  p95: string;
  tokens: string;
  cost: string;
  actualCost: number;
  equivalentCost: number;
  saving: number;
  unpriced: StatsSummary["unpriced"];
};

const DASH = "—";

function latency(ms: number | null | undefined): string {
  return typeof ms === "number" && Number.isFinite(ms) ? formatLatency(ms) : DASH;
}

/** Formats the window's totals for the stat cards. With no requests, rates and latencies show a dash. */
export function summarize(t: StatsSummary): Summary {
  const traffic = t.requests > 0;
  return {
    requests: formatCompactNumber(t.requests, 1),
    errorRate: traffic ? `${((t.errors / t.requests) * 100).toFixed(1)}%` : DASH,
    p50: traffic ? latency(t.latency_p50_ms) : DASH,
    p95: traffic ? latency(t.latency_p95_ms) : DASH,
    tokens: formatCompactNumber(t.total_tokens, 1),
    cost: formatCost(t.actual_cost_usd),
    actualCost: t.actual_cost_usd,
    equivalentCost: t.equivalent_cost_usd,
    saving: t.saving_usd,
    unpriced: t.unpriced,
  };
}

export type HealthCounts = Record<Provider["status"], number> & { fromTraffic: number };

const TRAFFIC_HEALTH_MAX_ERROR_RATE = 0.05;

/** Counts providers by status; fromTraffic is the subset of ok inferred from the selected window. */
export function healthCounts(items: Provider[], groups: StatsGroup[] = []): HealthCounts {
  const byProvider = new Map(groups.map(({ name, summary }) => [name, summary]));
  const counts: HealthCounts = { ok: 0, degraded: 0, down: 0, unknown: 0, fromTraffic: 0 };
  for (const { name, status } of items) {
    const traffic = status === "unknown" ? byProvider.get(name) : undefined;
    if (traffic && traffic.requests > 0 && traffic.errors / traffic.requests < TRAFFIC_HEALTH_MAX_ERROR_RATE) {
      counts.ok++;
      counts.fromTraffic++;
    } else {
      counts[status]++;
    }
  }
  return counts;
}

export type VolumeRow = { index: number; time: string; label: string; success: number; errors: number };

/** The bucket size of a series in seconds, from the gap between its first two points; an hour when unknown. */
export function bucketSeconds(series: StatsPoint[]): number {
  const [a, b] = series;
  if (!a || !b) return 3600;
  const gap = (Date.parse(b.time) - Date.parse(a.time)) / 1000;
  return Number.isFinite(gap) && gap > 0 ? gap : 3600;
}

/** Splits each bucket's requests into successes and errors for the stacked volume chart. */
export function volumeRows(series: StatsPoint[]): VolumeRow[] {
  const size = bucketSeconds(series);
  return series.map((p, index) => ({
    index,
    time: p.time,
    label: formatTimestamp(p.time, size),
    success: Math.max(p.requests - p.errors, 0),
    errors: p.errors,
  }));
}

export type ProviderRow = {
  name: string;
  promptTokens: number;
  completionTokens: number;
  totalTokens: number;
  cost: number;
  p50?: number;
  p95?: number;
};

/** One row per provider group, busiest first, for the per-provider charts. */
export function providerRows(groups: StatsGroup[]): ProviderRow[] {
  return groups
    .map(({ name, summary: s }) => ({
      name,
      promptTokens: s.prompt_tokens,
      completionTokens: s.completion_tokens,
      totalTokens: s.total_tokens,
      cost: s.actual_cost_usd,
      p50: s.latency_p50_ms ?? undefined,
      p95: s.latency_p95_ms ?? undefined,
    }))
    .sort((a, b) => b.totalTokens - a.totalTokens || a.name.localeCompare(b.name));
}

export type SeriesRow = {
  index: number;
  time: string;
  label: string;
  promptTokens: number;
  completionTokens: number;
  cost: number;
  p50?: number;
  p95?: number;
};

/** One row per bucket with tokens, cost and latency, for the charts over time. */
export function seriesRows(series: StatsPoint[]): SeriesRow[] {
  const size = bucketSeconds(series);
  return series.map((p, index) => ({
    index,
    time: p.time,
    label: formatTimestamp(p.time, size),
    promptTokens: p.prompt_tokens ?? 0,
    completionTokens: p.completion_tokens ?? 0,
    cost: p.actual_cost_usd ?? 0,
    p50: p.latency_p50_ms ?? undefined,
    p95: p.latency_p95_ms ?? undefined,
  }));
}

export type BreakdownRow = {
  name: string;
  requests: number;
  errorRate: number;
  totalTokens: number;
  actualCost: number;
  equivalentCost: number;
  saving: number;
  p95?: number;
};

/** One row per group, busiest first, for the breakdown table. */
export function breakdownRows(groups: StatsGroup[]): BreakdownRow[] {
  return groups
    .map(({ name, summary: s }) => ({
      name,
      requests: s.requests,
      errorRate: s.requests > 0 ? s.errors / s.requests : 0,
      totalTokens: s.total_tokens,
      actualCost: s.actual_cost_usd,
      equivalentCost: s.equivalent_cost_usd,
      saving: s.saving_usd,
      p95: s.latency_p95_ms ?? undefined,
    }))
    .sort((a, b) => b.requests - a.requests || a.name.localeCompare(b.name));
}

/**
 * One provider's quota as a few windows: each scope and length averaged over the accounts that reported it, with the
 * soonest reset. Unknown stays unknown; a window no account reported is left out.
 */
export function capacityWindows(p: QuotaProvider): QuotaWindow[] {
  const by = new Map<string, { w: QuotaWindow; sum: number; known: number }>();
  for (const { quota } of p.accounts) {
    for (const w of quota?.windows ?? []) {
      const key = `${w.scope}/${w.window}`;
      const at = by.get(key) ?? { w: { ...w, remaining: null, resets_at: null }, sum: 0, known: 0 };
      if (w.remaining != null) {
        at.sum += w.remaining;
        at.known += 1;
      }
      if (w.resets_at && (!at.w.resets_at || w.resets_at < at.w.resets_at)) at.w.resets_at = w.resets_at;
      by.set(key, at);
    }
  }
  return [...by.values()].map(({ w, sum, known }) => ({ ...w, remaining: known > 0 ? sum / known : null }));
}
