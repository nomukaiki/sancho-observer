// Findings for the Overview: what changed against the previous period, what is degrading and
// what looks anomalous. Thresholds match the MCP server's get_health_report and
// compare_periods tools (pkg/mcptools/insights.go), so the dashboard and agents agree.
import type { BreakdownRow, Event, GetSessionOutcomesResponse, GetToolUsabilityResponse, Stats } from "./gen/sancho/monitor/v1/analytics_pb";
import { ms, num, pct } from "./format";

export const MIN_CALLS = 20; // fewer calls are too noisy to judge
export const WARN_ERROR_RATE = 0.05;
export const CRIT_ERROR_RATE = 0.25;
export const TOOL_WARN_ERROR_RATE = 0.1;
const SLOWER_FACTOR = 1.5; // p95 at least 1.5× the previous period …
const SLOWER_MIN_DELTA_MS = 100; // … and at least 100 ms slower
const ABANDON_WARN = 0.1;

export type Severity = "critical" | "warning" | "info" | "good";
export const severityRank: Record<Severity, number> = { critical: 0, warning: 1, info: 2, good: 3 };

export type Flag = "new" | "gone" | "traffic_up" | "traffic_down" | "error_rate_up" | "error_rate_down" | "slower" | "faster";

export interface CmpRow {
  key: string;
  calls: number;
  callsPrev: number;
  errors: number;
  errorRate: number;
  errorRatePrev: number;
  p95: number;
  p95Prev: number;
  flags: Flag[];
  /** Higher = worse; used to sort "degrading" first. */
  score: number;
}

const n = (v: bigint | number | undefined) => Number(v ?? 0);

export function compareRows(cur: BreakdownRow[], prev: BreakdownRow[]): CmpRow[] {
  const p = new Map(prev.map((r) => [r.key, r.stats]));
  const keys = new Set([...cur.map((r) => r.key), ...prev.map((r) => r.key)]);
  const c = new Map(cur.map((r) => [r.key, r.stats]));
  const rows: CmpRow[] = [];
  for (const key of keys) {
    const s = c.get(key);
    const q = p.get(key);
    const row: CmpRow = {
      key,
      calls: n(s?.calls),
      callsPrev: n(q?.calls),
      errors: n(s?.errors),
      errorRate: s?.errorRate ?? 0,
      errorRatePrev: q?.errorRate ?? 0,
      p95: s?.p95Ms ?? 0,
      p95Prev: q?.p95Ms ?? 0,
      flags: [],
      score: 0,
    };
    row.flags = flagsFor(row);
    row.score = degradation(row);
    rows.push(row);
  }
  return rows;
}

export function flagsFor(r: CmpRow): Flag[] {
  const f: Flag[] = [];
  if (r.callsPrev === 0 && r.calls > 0) f.push("new");
  else if (r.calls === 0 && r.callsPrev >= MIN_CALLS) f.push("gone");
  else if (r.callsPrev >= MIN_CALLS && r.calls >= 2 * r.callsPrev) f.push("traffic_up");
  else if (r.callsPrev >= MIN_CALLS && r.calls <= 0.5 * r.callsPrev) f.push("traffic_down");
  if (r.calls >= MIN_CALLS) {
    if (r.errorRate >= WARN_ERROR_RATE && r.errorRate >= 2 * r.errorRatePrev && r.errorRate - r.errorRatePrev >= 0.02) f.push("error_rate_up");
    if (r.errorRatePrev >= WARN_ERROR_RATE && r.errorRate <= r.errorRatePrev / 2) f.push("error_rate_down");
    if (r.callsPrev >= MIN_CALLS && r.p95Prev > 0) {
      if (r.p95 >= SLOWER_FACTOR * r.p95Prev && r.p95 - r.p95Prev >= SLOWER_MIN_DELTA_MS) f.push("slower");
      else if (r.p95 * SLOWER_FACTOR <= r.p95Prev && r.p95Prev - r.p95 >= SLOWER_MIN_DELTA_MS) f.push("faster");
    }
  }
  return f;
}

function degradation(r: CmpRow): number {
  let s = 0;
  if (r.calls >= MIN_CALLS) s += r.errorRate * 100 + Math.max(0, r.errorRate - r.errorRatePrev) * 200;
  if (r.flags.includes("slower")) s += 20;
  if (r.flags.includes("gone")) s += 15;
  if (r.flags.includes("traffic_down")) s += 5;
  return s;
}

/** Relative change, or null when there is no baseline. */
export function change(cur: number, prev: number): number | null {
  if (!prev) return null;
  return (cur - prev) / prev;
}

export interface Finding {
  severity: Severity;
  title: string;
  detail?: string;
  /** Tool or client to filter by when clicked. */
  tool?: string;
  client?: string;
  /** Bucket index of an anomaly in the current series. */
  at?: number;
}

export interface Anomaly {
  index: number;
  kind: "traffic" | "errors" | "latency";
  value: number;
  typical: number;
}

/**
 * Robust spike detection: a bucket is anomalous when it is far above the median, measured in
 * median absolute deviations (MAD). Needs enough buckets with traffic to have a baseline.
 */
export function spikes(values: (number | null)[], kind: Anomaly["kind"], minValue: number): Anomaly[] {
  const xs = values.filter((v): v is number => v != null);
  if (xs.length < 12) return [];
  const med = median(xs);
  const mad = median(xs.map((v) => Math.abs(v - med))) || Math.max(1e-9, med * 0.1);
  const out: Anomaly[] = [];
  values.forEach((v, i) => {
    if (v == null || v < minValue) return;
    const z = (v - med) / (1.4826 * mad);
    if (z >= 6 && v >= 2 * Math.max(med, 1e-9)) out.push({ index: i, kind, value: v, typical: med });
  });
  // Keep the largest few so a noisy series doesn't flood the panel.
  return out.sort((a, b) => b.value / (b.typical || 1) - a.value / (a.typical || 1)).slice(0, 3).sort((a, b) => a.index - b.index);
}

function median(xs: number[]): number {
  if (xs.length === 0) return 0;
  const s = [...xs].sort((a, b) => a - b);
  const m = s.length >> 1;
  return s.length % 2 ? s[m] : (s[m - 1] + s[m]) / 2;
}

export interface Headline {
  cur?: Stats;
  prev?: Stats;
}

export interface FindingInput {
  headline: Headline;
  tools: CmpRow[];
  clients: CmpRow[];
  unusedTools: string[];
  toolsInCatalog: number;
  anomalies: Anomaly[];
  times: Date[];
  sessions?: GetSessionOutcomesResponse;
  usability?: GetToolUsabilityResponse;
  label: (key: string) => string;
}

export function findings(x: FindingInput): Finding[] {
  const out: Finding[] = [];
  const h = x.headline;
  const calls = n(h.cur?.calls);
  const callsPrev = n(h.prev?.calls);
  const er = h.cur?.errorRate ?? 0;
  const erPrev = h.prev?.errorRate ?? 0;
  if (calls >= MIN_CALLS && er >= WARN_ERROR_RATE) {
    out.push({ severity: er >= CRIT_ERROR_RATE ? "critical" : "warning", title: `${pct(er)} of all requests fail`, detail: `Previous period ${pct(erPrev)}.` });
  }
  if (callsPrev >= 100 && calls < 0.5 * callsPrev) {
    out.push({ severity: "warning", title: `Traffic fell ${pct(1 - calls / callsPrev)}`, detail: `${num(calls)} requests, down from ${num(callsPrev)}.` });
  } else if (callsPrev >= 100 && calls > 3 * callsPrev) {
    out.push({ severity: "info", title: `Traffic is ${(calls / callsPrev).toFixed(1)}× the previous period`, detail: `${num(calls)} requests, up from ${num(callsPrev)}.` });
  }
  const p95 = h.cur?.p95Ms ?? 0;
  const p95Prev = h.prev?.p95Ms ?? 0;
  if (calls >= MIN_CALLS && callsPrev >= MIN_CALLS && p95Prev > 0 && p95 >= SLOWER_FACTOR * p95Prev && p95 - p95Prev >= SLOWER_MIN_DELTA_MS) {
    out.push({ severity: "warning", title: `Latency p95 rose to ${ms(p95)}`, detail: `It was ${ms(p95Prev)} in the previous period.` });
  }

  for (const a of x.anomalies) {
    const when = x.times[a.index]?.toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
    const ratio = a.typical > 0 ? `${(a.value / a.typical).toFixed(a.value / a.typical >= 10 ? 0 : 1)}× typical` : "from nothing";
    const what = a.kind === "traffic" ? `${num(Math.round(a.value))} requests` : a.kind === "errors" ? `${num(Math.round(a.value))} errors` : `p95 ${ms(a.value)}`;
    out.push({
      severity: a.kind === "traffic" ? "info" : "warning",
      title: `${a.kind === "traffic" ? "Traffic" : a.kind === "errors" ? "Error" : "Latency"} spike at ${when}`,
      detail: `${what}, ${ratio}.`,
      at: a.index,
    });
  }

  for (const r of x.tools) {
    const name = r.key;
    if (r.calls >= MIN_CALLS && r.errorRate >= TOOL_WARN_ERROR_RATE) {
      out.push({
        severity: r.errorRate >= CRIT_ERROR_RATE ? "critical" : "warning",
        title: `${name} fails ${pct(r.errorRate)} of calls`,
        detail: `${num(r.errors)} of ${num(r.calls)}${r.flags.includes("error_rate_up") ? `, up from ${pct(r.errorRatePrev)}` : ""}.`,
        tool: name,
      });
    } else if (r.flags.includes("error_rate_up")) {
      out.push({ severity: "warning", title: `${name} error rate rose to ${pct(r.errorRate)}`, detail: `From ${pct(r.errorRatePrev)}.`, tool: name });
    }
    if (r.flags.includes("slower")) out.push({ severity: "warning", title: `${name} got slower`, detail: `p95 ${ms(r.p95)}, was ${ms(r.p95Prev)}.`, tool: name });
    if (r.flags.includes("gone")) out.push({ severity: "warning", title: `${name} is no longer called`, detail: `${num(r.callsPrev)} calls in the previous period.`, tool: name });
    if (r.flags.includes("new") && r.calls >= MIN_CALLS) out.push({ severity: "info", title: `${name} is new`, detail: `${num(r.calls)} calls, none before.`, tool: name });
    if (r.flags.includes("error_rate_down")) out.push({ severity: "good", title: `${name} recovered`, detail: `Error rate ${pct(r.errorRate)}, was ${pct(r.errorRatePrev)}.`, tool: name });
  }

  for (const r of x.clients) {
    const name = x.label(r.key);
    if (r.calls >= MIN_CALLS && r.errorRate >= TOOL_WARN_ERROR_RATE) {
      out.push({ severity: r.errorRate >= CRIT_ERROR_RATE ? "critical" : "warning", title: `${name} sees ${pct(r.errorRate)} errors`, detail: `${num(r.errors)} of ${num(r.calls)} requests from this client fail.`, client: r.key });
    }
    if (r.flags.includes("new") && r.calls >= MIN_CALLS) out.push({ severity: "info", title: `New client: ${name}`, detail: `${num(r.calls)} requests, none in the previous period.`, client: r.key });
    if (r.flags.includes("gone")) out.push({ severity: "info", title: `${name} stopped calling`, detail: `${num(r.callsPrev)} requests in the previous period.`, client: r.key });
    if (r.flags.includes("slower")) out.push({ severity: "warning", title: `Slower for ${name}`, detail: `p95 ${ms(r.p95)}, was ${ms(r.p95Prev)}.`, client: r.key });
  }

  const so = x.sessions?.totals?.outcomes;
  if (so && n(so.sessions) >= MIN_CALLS) {
    const done = n(so.sessions) - n(so.ongoing);
    const ab = done ? n(so.abandoned) / done : 0;
    if (ab >= ABANDON_WARN) {
      const worst = x.sessions!.byTool.find((t) => n(t.ended?.abandoned) > 0);
      out.push({
        severity: ab >= CRIT_ERROR_RATE ? "critical" : "warning",
        title: `${pct(ab)} of agent sessions are abandoned`,
        detail: worst ? `Most often right after ${worst.tool} (${num(n(worst.ended?.abandoned))} sessions).` : "Agents gave up right after a failure.",
        tool: worst?.tool,
      });
    }
  }

  for (const t of x.usability?.tools ?? []) {
    const f = t.flags.find((f) => f.severity === "critical") ?? t.flags.find((f) => f.severity === "warning");
    if (!f) continue;
    out.push({ severity: f.severity === "critical" ? "critical" : "warning", title: `Agents misuse ${t.tool}`, detail: usabilityText(f.kind, t), tool: t.tool });
  }
  for (const c of (x.usability?.changes ?? []).slice(0, 3)) {
    if (c.changed.includes("added") && !c.previousCatalogHash) continue;
    const b = c.before, a = c.after;
    let detail = `Changed: ${c.changed.join(", ")}.`;
    if (b && a && n(b.calls) && n(a.calls)) {
      const eb = n(b.errors) / n(b.calls), ea = n(a.errors) / n(a.calls);
      detail += ` Errors ${pct(eb)} → ${pct(ea)}, invalid params ${pct(b.invalidParamsRate)} → ${pct(a.invalidParamsRate)}.`;
    }
    out.push({ severity: "info", title: `${c.tool} definition changed`, detail, tool: c.tool });
  }

  if (x.unusedTools.length > 0 && x.toolsInCatalog > 0) {
    out.push({
      severity: "info",
      title: `${x.unusedTools.length} of ${x.toolsInCatalog} catalog items never called`,
      detail: list(x.unusedTools, 4) + ".",
    });
  }
  return out.sort((a, b) => severityRank[a.severity] - severityRank[b.severity]);
}

function usabilityText(kind: string, t: { invalidParamsRate: number; retryRate: number; hopRate: number; inputRequiredRate: number; responseTokensP95: number }): string {
  switch (kind) {
    case "invalid_params":
      return `${pct(t.invalidParamsRate)} of calls send invalid parameters.`;
    case "retries":
      return `Agents retry ${pct(t.retryRate)} of failed calls.`;
    case "wrong_tool_hops":
      return `${pct(t.hopRate)} of failures are followed by another tool.`;
    case "input_required":
      return `${pct(t.inputRequiredRate)} of calls need extra input.`;
    case "large_results":
      return `Results reach ~${num(Math.round(t.responseTokensP95))} tokens (p95).`;
    default:
      return kind;
  }
}

function list(names: string[], k: number): string {
  return names.length <= k ? names.join(", ") : `${names.slice(0, k).join(", ")} and ${names.length - k} more`;
}

export function overallStatus(fs: Finding[]): { tone: "good" | "warning" | "critical"; label: string } {
  if (fs.some((f) => f.severity === "critical")) return { tone: "critical", label: "Needs attention" };
  if (fs.some((f) => f.severity === "warning")) return { tone: "warning", label: "Degraded" };
  return { tone: "good", label: "Healthy" };
}

export interface ErrorGroup {
  target: string;
  pattern: string;
  sample: string;
  code?: number;
  count: number;
  last: Date;
  clients: Set<string>;
}

/** Groups failed events by tool and normalized message (ids, numbers and quoted values masked). */
export function groupErrors(events: Event[]): ErrorGroup[] {
  const m = new Map<string, ErrorGroup>();
  for (const e of events) {
    const pattern = errorPattern(e.errorMessage);
    const k = `${e.target}\u0000${pattern}`;
    const t = e.time ? new Date(Number(e.time.seconds) * 1000) : new Date(0);
    let g = m.get(k);
    if (!g) {
      g = { target: e.target, pattern, sample: e.errorMessage, code: e.errorCode, count: 0, last: t, clients: new Set() };
      m.set(k, g);
    }
    g.count++;
    if (t > g.last) g.last = t;
    if (e.client?.name) g.clients.add(e.client.name);
  }
  return [...m.values()].sort((a, b) => b.count - a.count);
}

export function errorPattern(msg: string): string {
  let s = msg
    .replace(/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/gi, "<id>")
    .replace(/"[^"]*"|'[^']*'/g, "<str>")
    .replace(/\b0x[0-9a-f]+\b|\b[0-9a-f]{16,}\b/gi, "<hex>")
    .replace(/\d+(\.\d+)?/g, "<n>")
    .replace(/\s+/g, " ")
    .trim();
  if (s.length > 200) s = s.slice(0, 200) + "…";
  return s || "(no message)";
}
