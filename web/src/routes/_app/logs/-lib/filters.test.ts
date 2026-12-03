import type { LogEntry } from "../../../../client";
import {
  type LogSummary,
  matchesLogFilters,
  mergeCatchUp,
  mergeLive,
  parseLogSearch,
  prependLive,
  rangeToWindow,
  toLogSummary,
} from "./filters";

test("parseLogSearch defaults and drops unknown values", () => {
  expect(parseLogSearch({})).toMatchObject({ page: 1, pageSize: 25, q: "", range: "24h" });
  expect(parseLogSearch({ status: "weird", range: "1y" })).toMatchObject({ status: undefined, range: "24h" });
  expect(parseLogSearch({ keyId: "k1", live: "true", log: "l1", from: "nope" })).toMatchObject({
    keyId: "k1",
    live: true,
    log: "l1",
    from: undefined,
  });
});

test("rangeToWindow", () => {
  const now = new Date("2026-10-14T10:00:00Z");
  expect(rangeToWindow(parseLogSearch({ range: "1h" }), now)).toEqual({
    from: "2026-10-14T09:00:00.000Z",
    to: "2026-10-14T10:00:00.000Z",
  });
  expect(
    rangeToWindow(parseLogSearch({ range: "custom", from: "2026-10-01T00:00:00Z", to: "2026-10-02T00:00:00Z" }), now),
  ).toEqual({ from: "2026-10-01T00:00:00.000Z", to: "2026-10-02T00:00:00.000Z" });
  // A custom range without its ends falls back to the last day.
  expect(rangeToWindow(parseLogSearch({ range: "custom" }), now).from).toBe("2026-10-13T10:00:00.000Z");
});

test("matchesLogFilters applies every set filter", () => {
  const l = {
    status: "error",
    provider: "or",
    alias: "fast",
    model: "x",
    keyId: "k1",
    ts: "2026-10-14T10:00:00Z",
  } as LogSummary;
  expect(matchesLogFilters(l, parseLogSearch({ status: "error", provider: "or" }))).toBe(true);
  expect(matchesLogFilters(l, parseLogSearch({ alias: "slow" }))).toBe(false);
  expect(matchesLogFilters(l, parseLogSearch({ keyId: "k2" }))).toBe(false);
  expect(matchesLogFilters(l, parseLogSearch({ servedModel: "or/x" }))).toBe(true);
  expect(matchesLogFilters(l, parseLogSearch({ servedModel: "or/y" }))).toBe(false);
  expect(matchesLogFilters(l, parseLogSearch({ q: "FAST" }))).toBe(true); // case-insensitive over alias, model, provider, key name
  expect(matchesLogFilters({ ...l, keyName: "Laptop" }, parseLogSearch({ q: "lap" }))).toBe(true);
  expect(matchesLogFilters(l, parseLogSearch({ q: "nothing" }))).toBe(false);
});

test("prependLive caps and de-duplicates", () => {
  const a = { id: "a" } as LogSummary,
    b = { id: "b" } as LogSummary;
  expect(prependLive([a], [b], 1).map((l) => l.id)).toEqual(["b"]);
  expect(prependLive([a], [a], 5).map((l) => l.id)).toEqual(["a"]);
  expect(prependLive([a], [b], 5).map((l) => l.id)).toEqual(["b", "a"]);
  // a batch arrives oldest first and lands newest on top
  const c = { ...a, id: "c" };
  expect(prependLive([a], [b, c], 5).map((l) => l.id)).toEqual(["c", "b", "a"]);
});

test("mergeLive adds missed rows by time, de-duplicates and caps", () => {
  const row = (id: string, sec: number) => ({ id, ts: new Date(sec * 1000).toISOString() }) as LogSummary;
  const ids = (l: LogSummary[]) => l.map((r) => r.id);
  expect(ids(mergeLive([row("b", 2)], [row("c", 3), row("b", 2), row("a", 1)], 5))).toEqual(["c", "b", "a"]);
  // a page longer than the cap, with nothing missed: the newest rows stay, the older page rows do not displace them
  const live = [row("e", 5), row("d", 4)];
  expect(ids(mergeLive(live, [row("e", 5), row("d", 4), row("c", 3), row("b", 2), row("a", 1)], 2))).toEqual([
    "e",
    "d",
  ]);
});

test("mergeCatchUp ignores a page read under other filters", () => {
  const row = (id: string) => ({ id, ts: "2026-10-14T10:00:00Z" }) as LogSummary;
  const state = { key: "slow", rows: [row("s")] };
  expect(mergeCatchUp(state, "fast", [row("f")], 5)).toBe(state);
  expect(mergeCatchUp(null, "fast", [row("f")], 5)).toBeNull();
  expect(mergeCatchUp(state, "slow", [row("t")], 5)?.rows.map((l) => l.id)).toEqual(["s", "t"]);
});

test("toLogSummary maps an entry and marks fallbacks", () => {
  const e: LogEntry = {
    id: "l2",
    parent_id: "l1",
    attempt: 2,
    time: "2026-10-14T10:00:00Z",
    key: "k1",
    key_name: "ci",
    alias: "fast",
    provider: "or",
    model: "x",
    status: "success",
    status_code: 200,
    latency_ms: 120,
    tokens: { prompt: 10, completion: 5, total: 15 },
    cost_usd: 9.99,
    actual_cost_usd: 0.001,
    equivalent_cost_usd: 0.005,
    saving_usd: 0.004,
    actual_state: "estimated",
    equivalent_state: "exact",
    stream: true,
  };
  expect(toLogSummary(e)).toEqual({
    id: "l2",
    ts: "2026-10-14T10:00:00Z",
    status: "success",
    provider: "or",
    model: "x",
    alias: "fast",
    keyId: "k1",
    keyName: "ci",
    statusCode: 200,
    latencyMs: 120,
    tokens: { prompt: 10, completion: 5, total: 15 },
    actualCostUsd: 0.001,
    equivalentCostUsd: 0.005,
    savingUsd: 0.004,
    actualState: "estimated",
    equivalentState: "exact",
    stream: true,
    fallback: true,
    error: undefined,
  });
  expect(toLogSummary({ ...e, parent_id: undefined, attempt: 1 }).fallback).toBe(false);
});
