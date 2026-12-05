import { useEffect, useMemo, useState } from "react";
import { analyticsApi, fromDate, toDate } from "../api";
import { useAsync } from "../useAsync";
import { CatalogItemKind, Dimension, type TimeSeries } from "../gen/sancho/monitor/v1/analytics_pb";
import { BarList } from "../components/BarList";
import { LineChart, type Series } from "../components/LineChart";
import { OutcomeBars, type OutcomePart } from "../components/OutcomeBars";
import { Cell, Delta, Kpi, PartsBar, Panel, Sparkline } from "../components/board";
import { ErrorNotice } from "../components/ui";
import { FilterChips, RangePicker, withFilter, type FilterInit } from "../filters";
import { seriesColor } from "../colors";
import { UNIDENTIFIED, UNIDENTIFIED_HINT } from "../clients";
import { ago, ms, num, pct, short } from "../format";
import {
  compareRows,
  findings as buildFindings,
  groupErrors,
  overallStatus,
  spikes,
  type CmpRow,
  type Finding,
  type Flag,
} from "../insights";

/** Bucket size per range, fixed so the current and previous period line up point by point. */
const STEP: Record<number, number> = { 3600: 60, 86400: 600, [7 * 86400]: 3600, [30 * 86400]: 21600 };
const ERROR_STATUSES = ["tool_error", "protocol_error", "timeout"];
/** Dimensions that are constant within a session (GetSessionOutcomes accepts only these). */
const SESSION_DIMS = new Set([Dimension.CLIENT_NAME, Dimension.CLIENT_VERSION, Dimension.PROTOCOL_VERSION, Dimension.TRANSPORT, Dimension.SERVER_VERSION]);

const OUTCOME_PARTS: (OutcomePart & { key: "clean" | "struggling" | "abandoned" | "ongoing" })[] = [
  { key: "clean", label: "Clean", color: "var(--good)" },
  { key: "struggling", label: "Struggling", color: "var(--warning)" },
  { key: "abandoned", label: "Abandoned", color: "var(--critical)" },
  { key: "ongoing", label: "Ongoing", color: "var(--series-other)" },
];

const STATUS_COLOR: Record<string, string> = {
  ok: "var(--good)",
  tool_error: "var(--critical)",
  protocol_error: "var(--series-6)",
  timeout: "var(--series-2)",
  input_required: "var(--warning)",
  cancelled: "var(--series-other)",
};

export function Overview({ serverId }: { serverId: string }) {
  const [rangeSecs, setRangeSecs] = useState(86400);
  const [filters, setFilters] = useState<FilterInit[]>([]);
  const [tick, setTick] = useState(0);
  const [autoSecs, setAutoSecs] = useState(0);
  const [compare, setCompare] = useState(true);

  useEffect(() => {
    if (!autoSecs) return;
    const id = setInterval(() => setTick((t) => t + 1), autoSecs * 1000);
    return () => clearInterval(id);
  }, [autoSecs]);

  const { range, prevRange, updated } = useMemo(() => {
    const end = new Date();
    const start = new Date(end.getTime() - rangeSecs * 1000);
    const pstart = new Date(start.getTime() - rangeSecs * 1000);
    return {
      range: { start: fromDate(start), end: fromDate(end) },
      prevRange: { start: fromDate(pstart), end: fromDate(start) },
      updated: end,
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rangeSecs, tick]);
  const stepSeconds = STEP[rangeSecs] ?? 0;
  const base = { serverId, range, filters };
  const prev = { serverId, range: prevRange, filters };
  const deps = [serverId, range, filters];
  const toolFilters = withFilter(filters, Dimension.METHOD, "tools/call");
  const sessionFilters = filters.filter((f) => SESSION_DIMS.has(f.dimension));

  const overview = useAsync(() => analyticsApi.getOverview(base), deps);
  const overviewPrev = useAsync(() => analyticsApi.getOverview(prev), deps);
  const total = useAsync(() => analyticsApi.getTimeSeries({ ...base, stepSeconds }), deps);
  const totalPrev = useAsync(() => analyticsApi.getTimeSeries({ ...prev, stepSeconds }), deps);
  const byClient = useAsync(() => analyticsApi.getTimeSeries({ ...base, stepSeconds, groupBy: Dimension.CLIENT_NAME, limit: 6 }), deps);
  const tools = useAsync(() => analyticsApi.getBreakdown({ ...base, filters: toolFilters, dimension: Dimension.TARGET, limit: 50 }), deps);
  const toolsPrev = useAsync(() => analyticsApi.getBreakdown({ ...prev, filters: toolFilters, dimension: Dimension.TARGET, limit: 50 }), deps);
  const clients = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.CLIENT_NAME, limit: 20 }), deps);
  const clientsPrev = useAsync(() => analyticsApi.getBreakdown({ ...prev, dimension: Dimension.CLIENT_NAME, limit: 20 }), deps);
  const clientVersions = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.CLIENT_VERSION, limit: 10 }), deps);
  const statuses = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.STATUS, limit: 10 }), deps);
  const methods = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.METHOD, limit: 10 }), deps);
  const protocols = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.PROTOCOL_VERSION, limit: 10 }), deps);
  const transports = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.TRANSPORT, limit: 10 }), deps);
  const versions = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.SERVER_VERSION, limit: 10 }), deps);
  const errorEvents = useAsync(
    () => analyticsApi.listEvents({ ...base, filters: [...filters.filter((f) => f.dimension !== Dimension.STATUS), { dimension: Dimension.STATUS, values: ERROR_STATUSES }], pageSize: 500 }),
    deps,
  );
  const sessions = useAsync(() => analyticsApi.getSessionOutcomes({ serverId, range, filters: sessionFilters, stepSeconds, limit: 10 }), deps);
  const usability = useAsync(() => analyticsApi.getToolUsability({ serverId, range, limit: 100 }), [serverId, range]);
  const catalog = useAsync(() => analyticsApi.getCatalogUsage({ serverId, range }), [serverId, range]);
  const transitions = useAsync(() => analyticsApi.getToolTransitions({ serverId, range, limit: 12 }), [serverId, range]);

  const st = overview.data?.stats;
  const sp = overviewPrev.data?.stats;
  const add = (d: Dimension) => (v: string) => setFilters((f) => withFilter(f, d, v));
  const clientLabel = (k: string) => k || UNIDENTIFIED;

  // Series of the whole server, current and previous period, aligned by bucket index.
  const cur = total.data?.series[0];
  const old = totalPrev.data?.series[0];
  const times = useMemo(() => cur?.points.map((p) => toDate(p.time)!) ?? [], [cur]);
  const pick = (s: TimeSeries | undefined, f: (calls: number, p: NonNullable<TimeSeries["points"][number]["stats"]>) => number | null) =>
    s?.points.map((p) => {
      const c = Number(p.stats?.calls ?? 0);
      return p.stats ? f(c, p.stats) : null;
    }) ?? [];
  const calls = pick(cur, (c) => c);
  const callsPrev = pick(old, (c) => c);
  const errs = pick(cur, (_, s) => Number(s.errors));
  const errRate = pick(cur, (c, s) => (c ? s.errorRate : null));
  const errRatePrev = pick(old, (c, s) => (c ? s.errorRate : null));
  const p50 = pick(cur, (c, s) => (c ? s.p50Ms : null));
  const p95 = pick(cur, (c, s) => (c ? s.p95Ms : null));
  const p99 = pick(cur, (c, s) => (c ? s.p99Ms : null));
  const p95Prev = pick(old, (c, s) => (c ? s.p95Ms : null));

  const anomalies = useMemo(
    () => [...spikes(calls, "traffic", 5), ...spikes(errs, "errors", 3)],
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [total.data],
  );

  const toolRows = useMemo(() => compareRows(tools.data?.rows ?? [], toolsPrev.data?.rows ?? []), [tools.data, toolsPrev.data]);
  const clientRows = useMemo(() => compareRows(clients.data?.rows ?? [], clientsPrev.data?.rows ?? []), [clients.data, clientsPrev.data]);
  const catalogItems = catalog.data?.items ?? [];
  const unused = catalogItems.filter((i) => i.inCatalog && Number(i.stats?.calls ?? 0) === 0);
  const inCatalog = catalogItems.filter((i) => i.inCatalog).length;

  const found = useMemo(
    () =>
      buildFindings({
        headline: { cur: st, prev: sp },
        tools: toolRows,
        clients: clientRows,
        unusedTools: unused.map((i) => i.name),
        toolsInCatalog: inCatalog,
        anomalies,
        times,
        sessions: sessions.data,
        usability: usability.data,
        label: clientLabel,
      }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [st, sp, toolRows, clientRows, catalog.data, anomalies, times, sessions.data, usability.data],
  );
  const status = overallStatus(found);
  const loadingCore = !overview.data || !overviewPrev.data;

  const clientChart: Series[] = useMemo(() => {
    const series = byClient.data?.series ?? [];
    const out: Series[] = series.map((s) => ({
      key: s.key,
      label: clientLabel(s.key),
      color: seriesColor("client", s.key),
      values: s.points.map((p) => Number(p.stats?.calls ?? 0)),
    }));
    if (compare && callsPrev.length) out.push({ key: "__prev", label: "All, previous period", color: "var(--text-muted)", values: callsPrev, dashed: true });
    return out;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [byClient.data, totalPrev.data, compare]);

  const so = sessions.data?.totals?.outcomes;
  const sessionsDone = so ? Number(so.sessions) - Number(so.ongoing) : 0;
  const cleanRate = so && sessionsDone ? Number(so.clean) / sessionsDone : null;
  const errorGroups = useMemo(() => groupErrors(errorEvents.data?.events ?? []), [errorEvents.data]);
  const statusRows = statuses.data?.rows ?? [];
  const stepLabel = stepSeconds >= 3600 ? `${stepSeconds / 3600}h` : `${stepSeconds / 60}m`;
  const errorMarkers = anomalies.filter((a) => a.kind === "errors").map((a) => a.index);
  const trafficMarkers = anomalies.filter((a) => a.kind === "traffic").map((a) => a.index);

  const onFinding = (f: Finding) => {
    if (f.tool) add(Dimension.TARGET)(f.tool);
    else if (f.client !== undefined) add(Dimension.CLIENT_NAME)(f.client);
  };

  return (
    <div className="stack board-page">
      <div className="toolbar">
        <RangePicker value={rangeSecs} onChange={setRangeSecs} />
        <label className="check small">
          <input type="checkbox" checked={compare} onChange={(e) => setCompare(e.target.checked)} />
          Compare with previous {rangeName(rangeSecs)}
        </label>
        <FilterChips filters={filters} onChange={setFilters} />
        <div className="spacer" />
        <span className="muted small">Updated {updated.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" })}</span>
        <select aria-label="Auto refresh" value={autoSecs} onChange={(e) => setAutoSecs(Number(e.target.value))}>
          <option value={0}>Auto-refresh off</option>
          <option value={30}>Every 30 s</option>
          <option value={60}>Every minute</option>
          <option value={300}>Every 5 minutes</option>
        </select>
        <button onClick={() => setTick((t) => t + 1)}>Refresh</button>
      </div>
      <ErrorNotice error={overview.error} />

      <div className="kpis">
        <Kpi
          label="Requests"
          value={st ? short(st.calls) : "…"}
          delta={st && sp && <Delta cur={Number(st.calls)} prev={Number(sp.calls)} />}
          foot={overview.data ? `${num(overview.data.toolCalls)} tool calls` : undefined}
          spark={<Sparkline values={calls} prev={compare ? callsPrev : undefined} />}
        />
        <Kpi
          label="Error rate"
          value={st ? (st.calls ? pct(st.errorRate) : "–") : "…"}
          delta={st && sp && sp.calls > 0n && <Delta cur={st.errorRate} prev={sp.errorRate} mode="points" goodWhen="down" />}
          foot={st ? `${num(st.errors)} errors` : undefined}
          tone={st && Number(st.calls) >= 20 ? (st.errorRate >= 0.25 ? "critical" : st.errorRate >= 0.05 ? "warning" : undefined) : undefined}
          spark={<Sparkline values={errRate} prev={compare ? errRatePrev : undefined} color="var(--critical)" />}
        />
        <Kpi
          label="Latency p95"
          value={st ? ms(st.p95Ms) : "…"}
          delta={st && sp && sp.p95Ms > 0 && <Delta cur={st.p95Ms} prev={sp.p95Ms} goodWhen="down" />}
          foot={st ? `p50 ${ms(st.p50Ms)} · p99 ${ms(st.p99Ms)}` : undefined}
          spark={<Sparkline values={p95} prev={compare ? p95Prev : undefined} color="var(--series-2)" />}
        />
        <Kpi
          label="Agent sessions"
          value={so ? short(so.sessions) : "…"}
          delta={cleanRate != null ? <span className={`delta ${cleanRate >= 0.9 ? "better" : cleanRate >= 0.75 ? "flat" : "worse"}`}>{pct(cleanRate)} clean</span> : undefined}
          foot={so ? `${num(so.abandoned)} abandoned · ${num(so.struggling)} struggling` : undefined}
          tone={cleanRate != null && sessionsDone >= 20 && cleanRate < 0.75 ? "warning" : undefined}
        />
        <Kpi
          label="Clients"
          value={overview.data ? num(overview.data.distinctClients) : "…"}
          delta={overview.data && overviewPrev.data && <Delta cur={Number(overview.data.distinctClients)} prev={Number(overviewPrev.data.distinctClients)} />}
          foot={newCount(clientRows) ? `${newCount(clientRows)} new this period` : "distinct agents"}
        />
        <Kpi
          label="Tools used"
          value={overview.data ? num(overview.data.distinctTargets) : "…"}
          delta={inCatalog ? <span className="delta flat">{pct((inCatalog - unused.length) / inCatalog)} of catalog</span> : undefined}
          foot={unused.length ? `${unused.length} never called` : "tools, prompts and resources"}
        />
        {st && (st.activeUsers > 0n || st.activeAccounts > 0n) && (
          <Kpi
            label="Active users"
            value={num(st.activeUsers)}
            delta={sp && <Delta cur={Number(st.activeUsers)} prev={Number(sp.activeUsers)} goodWhen="up" />}
            foot={`${num(st.activeAccounts)} accounts`}
          />
        )}
        <Kpi
          label="Input required"
          value={overview.data ? num(overview.data.inputRequired) : "…"}
          delta={overview.data && overviewPrev.data && <Delta cur={Number(overview.data.inputRequired)} prev={Number(overviewPrev.data.inputRequired)} />}
          foot="elicitation round-trips"
        />
      </div>

      <div className="board">
        <Cell xl={3} l={4} className="tall">
          <Panel
            title="What needs attention"
            question={`Findings against the previous ${rangeName(rangeSecs)}`}
            right={!loadingCore && <span className={`badge ${status.tone}`}>{status.label}</span>}
            flush
            className="insights"
          >
            {loadingCore ? (
              <div className="empty">Analysing…</div>
            ) : found.length === 0 ? (
              <div className="all-clear">
                <b>Nothing unusual.</b>
                <span className="muted">
                  {st && Number(st.calls) > 0
                    ? `${num(st.calls)} requests, ${pct(st.errorRate)} errors, p95 ${ms(st.p95Ms)}: in line with the previous ${rangeName(rangeSecs)}.`
                    : "No traffic in this range."}
                </span>
              </div>
            ) : (
              <ul className="findings">
                {found.map((f, i) => (
                  <li key={i} className={`sev-${f.severity}`}>
                    <button className="finding" onClick={() => onFinding(f)} disabled={!f.tool && f.client === undefined} title={f.tool || f.client !== undefined ? "Filter the dashboard by this" : undefined}>
                      <span className="sev">{sevLabel[f.severity]}</span>
                      <span className="f-title">{f.title}</span>
                      {f.detail && <span className="f-detail">{f.detail}</span>}
                    </button>
                  </li>
                ))}
              </ul>
            )}
          </Panel>
        </Cell>

        <Cell xl={5} l={8}>
          <Panel
            title="Traffic by client"
            question="Who is calling, and is it more or less than before?"
            right={<span className="hint">per {stepLabel}{trafficMarkers.length ? ` · ${trafficMarkers.length} spike${trafficMarkers.length > 1 ? "s" : ""}` : ""}</span>}
          >
            <ErrorNotice error={byClient.error} />
            <LineChart title="Requests over time by client" times={times} series={clientChart} format={(v) => short(v)} height={240} markers={trafficMarkers} />
          </Panel>
        </Cell>

        <Cell xl={4} l={8} m={6}>
          <Panel title="Latency" question="Is the server getting slower?" right={st && <span className="hint">p95 {ms(st.p95Ms)}{sp && sp.p95Ms > 0 ? ` · was ${ms(sp.p95Ms)}` : ""}</span>}>
            <ErrorNotice error={total.error} />
            <LineChart
              title="Latency p50, p95 and p99 over time"
              times={times}
              height={240}
              format={ms}
              series={[
                { key: "p50", label: "p50", color: "var(--series-1)", values: p50 },
                { key: "p95", label: "p95", color: "var(--series-2)", values: p95 },
                { key: "p99", label: "p99", color: "var(--series-4)", values: p99 },
                ...(compare && p95Prev.length ? [{ key: "p95prev", label: "p95, previous period", color: "var(--text-muted)", values: p95Prev, dashed: true }] : []),
              ]}
            />
          </Panel>
        </Cell>

        <Cell xl={5} l={6} m={6}>
          <Panel
            title="Errors"
            question="How often do calls fail, and how?"
            right={st && <span className="hint">{num(st.errors)} errors · {st.calls ? pct(st.errorRate) : "–"}</span>}
          >
            <PartsBar
              parts={statusRows.map((r) => ({ key: r.key, label: r.key.replace("_", " ") || "unknown", value: Number(r.stats?.calls ?? 0), color: STATUS_COLOR[r.key] ?? "var(--series-other)" }))}
            />
            <LineChart
              title="Error rate over time"
              times={times}
              height={180}
              format={(v) => pct(v)}
              markers={errorMarkers}
              series={[
                { key: "rate", label: "Error rate", color: "var(--critical)", values: errRate, fill: true },
                ...(compare && errRatePrev.length ? [{ key: "prev", label: "Previous period", color: "var(--text-muted)", values: errRatePrev, dashed: true }] : []),
              ]}
            />
          </Panel>
        </Cell>

        <Cell xl={4} l={6} m={6}>
          <Panel
            title="Agent sessions"
            question="Do agents finish what they start?"
            right={sessions.data && <a className="hint" href={`#/servers/${serverId}/sessions`}>Sessions →</a>}
          >
            <ErrorNotice error={sessions.error} />
            {so && (
              <PartsBar parts={OUTCOME_PARTS.map((p) => ({ key: p.key, label: p.label, value: Number(so[p.key] ?? 0n), color: p.color }))} />
            )}
            <OutcomeBars
              title="Session outcomes over time"
              height={150}
              legend={false}
              parts={OUTCOME_PARTS}
              data={(sessions.data?.series ?? []).map((b) => ({ time: toDate(b.time)!, values: OUTCOME_PARTS.map((p) => Number(b.outcomes?.[p.key] ?? 0n)) }))}
            />
            {sessions.data?.totals && Number(so?.sessions ?? 0) > 0 && (
              <div className="mini-stats">
                <span>
                  <b>{sessions.data.totals.p50Calls}</b> calls per session (median)
                </span>
                <span>
                  <b>{ms(sessions.data.totals.p50DurationMs)}</b> median length
                </span>
                {Number(sessions.data.ungroupedCalls) > 0 && <span className="muted">{num(sessions.data.ungroupedCalls)} calls without a session</span>}
              </div>
            )}
          </Panel>
        </Cell>

        <Cell xl={5} l={7}>
          <Panel title="Tools" question="Which tools are degrading? Worst first, against the previous period." flush right={<span className="hint">tools/call · click to filter</span>}>
            <ErrorNotice error={tools.error} />
            <MoversTable rows={toolRows} keyLabel="Tool" onSelect={add(Dimension.TARGET)} empty="No tool calls in range" />
          </Panel>
        </Cell>

        <Cell xl={4} l={5} m={6}>
          <Panel title="Clients" question="Which agents have problems, and who is new?" flush right={<span className="hint">click to filter</span>}>
            <ErrorNotice error={clients.error} />
            <MoversTable rows={clientRows} keyLabel="Client" onSelect={add(Dimension.CLIENT_NAME)} label={clientLabel} labelHint={UNIDENTIFIED_HINT} compact />
          </Panel>
        </Cell>

        <Cell xl={3} l={4} m={6}>
          <Panel title="Server versions" question="What is deployed, and did a release change things?" flush>
            <BarList keyLabel="Version" rows={versions.data?.rows ?? []} onSelect={add(Dimension.SERVER_VERSION)} noneLabel="(not set)" empty="No version reported" />
          </Panel>
        </Cell>

        <Cell xl={6} l={12}>
          <Panel
            title="Top errors"
            question="What exactly fails? Grouped by tool and message."
            flush
            right={<a className="hint" href={`#/servers/${serverId}/events`}>Events →</a>}
          >
            <ErrorNotice error={errorEvents.error} />
            <ErrorTable groups={errorGroups} truncated={!!errorEvents.data?.nextPageToken} onSelect={add(Dimension.TARGET)} />
          </Panel>
        </Cell>

        <Cell xl={3} l={4} m={6}>
          <Panel title="Tool sequences" question="What do agents call next?" flush>
            <ErrorNotice error={transitions.error} />
            <div className="table-wrap scroll">
              <table className="dense">
                <thead>
                  <tr>
                    <th>After</th>
                    <th>Next</th>
                    <th className="num">Times</th>
                  </tr>
                </thead>
                <tbody>
                  {transitions.data?.transitions.map((t) => (
                    <tr key={`${t.from}->${t.to}`}>
                      <td className="key">{t.from || <span className="muted">(start)</span>}</td>
                      <td className="key">{t.to}</td>
                      <td className="num">{num(t.count)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
              {transitions.data && transitions.data.transitions.length === 0 && <div className="empty">No sessions with tool calls</div>}
            </div>
          </Panel>
        </Cell>

        <Cell xl={3} l={4} m={6}>
          <Panel
            title="Catalog coverage"
            question="Which tools do agents ignore?"
            flush
            right={catalog.data?.catalogTime && <span className="hint">snapshot {ago(toDate(catalog.data.catalogTime))}</span>}
          >
            <ErrorNotice error={catalog.error} />
            {inCatalog > 0 && (
              <div className="coverage">
                <div className="coverage-bar">
                  <span style={{ width: `${((inCatalog - unused.length) / inCatalog) * 100}%` }} />
                </div>
                <span className="small muted">
                  {inCatalog - unused.length} of {inCatalog} used
                </span>
              </div>
            )}
            <div className="table-wrap scroll">
              <table className="dense">
                <tbody>
                  {[...catalogItems]
                    .sort((a, b) => Number(a.stats?.calls ?? 0) - Number(b.stats?.calls ?? 0) || a.name.localeCompare(b.name))
                    .map((i) => {
                      const c = Number(i.stats?.calls ?? 0);
                      return (
                        <tr key={`${i.kind}-${i.name}`}>
                          <td className="muted small">{kindLabel[i.kind]}</td>
                          <td className="key" title={i.description}>{i.name}</td>
                          <td className="num">{num(c)}</td>
                          <td>
                            {!i.inCatalog ? <span className="badge warning">not in catalog</span> : c === 0 ? <span className="badge neutral">never called</span> : <span className="badge good">used</span>}
                          </td>
                        </tr>
                      );
                    })}
                </tbody>
              </table>
              {catalog.data && catalogItems.length === 0 && <div className="empty">No catalog snapshot received</div>}
            </div>
          </Panel>
        </Cell>

        <Cell xl={3} l={3} m={6}>
          <Panel title="Methods" flush>
            <BarList keyLabel="Method" rows={methods.data?.rows ?? []} onSelect={add(Dimension.METHOD)} />
          </Panel>
        </Cell>
        <Cell xl={3} l={3} m={6}>
          <Panel title="Protocol versions" flush>
            <BarList keyLabel="Protocol" rows={protocols.data?.rows ?? []} onSelect={add(Dimension.PROTOCOL_VERSION)} />
          </Panel>
        </Cell>
        <Cell xl={3} l={3} m={6}>
          <Panel title="Transports" flush>
            <BarList keyLabel="Transport" rows={transports.data?.rows ?? []} onSelect={add(Dimension.TRANSPORT)} />
          </Panel>
        </Cell>
        <Cell xl={3} l={3} m={6}>
          <Panel title="Client versions" flush>
            <BarList keyLabel="Version" rows={clientVersions.data?.rows ?? []} onSelect={add(Dimension.CLIENT_VERSION)} noneLabel="(not sent)" />
          </Panel>
        </Cell>
      </div>
    </div>
  );
}

const sevLabel = { critical: "Critical", warning: "Warning", info: "Change", good: "Better" } as const;

function rangeName(secs: number): string {
  return secs === 3600 ? "hour" : secs === 86400 ? "24 hours" : secs === 7 * 86400 ? "7 days" : "30 days";
}

function newCount(rows: CmpRow[]): number {
  return rows.filter((r) => r.flags.includes("new")).length;
}

const flagBadge: Partial<Record<Flag, [string, string]>> = {
  error_rate_up: ["critical", "errors up"],
  slower: ["warning", "slower"],
  gone: ["warning", "gone"],
  traffic_down: ["neutral", "traffic down"],
  traffic_up: ["neutral", "traffic up"],
  new: ["neutral", "new"],
  error_rate_down: ["good", "recovered"],
  faster: ["good", "faster"],
};

/** Ranked rows with change against the previous period; the worst-degrading first. */
function MoversTable({ rows, keyLabel, onSelect, empty = "No data", label, labelHint, compact }: {
  rows: CmpRow[];
  keyLabel: string;
  onSelect: (k: string) => void;
  empty?: string;
  label?: (k: string) => string;
  labelHint?: string;
  compact?: boolean;
}) {
  if (rows.length === 0) return <div className="empty">{empty}</div>;
  const sorted = [...rows].sort((a, b) => b.score - a.score || b.calls - a.calls).slice(0, 14);
  const max = Math.max(1, ...rows.map((r) => r.calls));
  return (
    <div className="table-wrap">
      <table className="dense movers">
        <thead>
          <tr>
            <th>{keyLabel}</th>
            <th className="num">Calls</th>
            {!compact && <th className="bar-cell" aria-hidden />}
            <th className="num">Errors</th>
            <th className="num">p95</th>
            <th>Signal</th>
          </tr>
        </thead>
        <tbody>
          {sorted.map((r) => {
            const tone = r.calls >= 20 && r.errorRate >= 0.25 ? "critical" : r.calls >= 20 && r.errorRate >= 0.1 ? "warning" : "";
            return (
              <tr key={r.key} className="clickable" onClick={() => onSelect(r.key)} title={`Filter by ${label ? label(r.key) : r.key}`}>
                <td className="key" title={!r.key ? labelHint : undefined}>
                  {r.key ? (label ? label(r.key) : r.key) : <span className="muted">{label ? label(r.key) : "(none)"}</span>}
                </td>
                <td className="num">
                  {num(r.calls)} <Delta cur={r.calls} prev={r.callsPrev} />
                </td>
                {!compact && (
                  <td className="bar-cell">
                    <div className="bar" style={{ width: `${(r.calls / max) * 100}%` }} />
                  </td>
                )}
                <td className={`num ${tone ? `tone-${tone}` : ""}`}>
                  {r.calls ? pct(r.errorRate) : "–"} {r.calls > 0 && r.callsPrev > 0 && <Delta cur={r.errorRate} prev={r.errorRatePrev} mode="points" goodWhen="down" />}
                </td>
                <td className="num">
                  {ms(r.p95)} {r.p95 > 0 && r.p95Prev > 0 && <Delta cur={r.p95} prev={r.p95Prev} goodWhen="down" />}
                </td>
                <td className="signals">
                  {r.flags.map((f) => {
                    const b = flagBadge[f];
                    return b ? (
                      <span key={f} className={`badge ${b[0]}`}>
                        {b[1]}
                      </span>
                    ) : null;
                  })}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

function ErrorTable({ groups, truncated, onSelect }: { groups: ReturnType<typeof groupErrors>; truncated: boolean; onSelect: (k: string) => void }) {
  if (groups.length === 0) return <div className="empty">No failed calls in range</div>;
  return (
    <div className="table-wrap scroll">
      <table className="dense">
        <thead>
          <tr>
            <th>Tool</th>
            <th>Error</th>
            <th className="num">Count</th>
            <th>Clients</th>
            <th className="num">Last seen</th>
          </tr>
        </thead>
        <tbody>
          {groups.slice(0, 15).map((g) => (
            <tr key={`${g.target}-${g.pattern}`} className="clickable" onClick={() => g.target && onSelect(g.target)} title={g.sample}>
              <td className="key">{g.target || <span className="muted">(none)</span>}</td>
              <td className="err-msg">
                {g.code != null && <code className="code">{g.code}</code>} {g.pattern}
              </td>
              <td className="num">{num(g.count)}</td>
              <td className="muted small">{[...g.clients].slice(0, 3).join(", ") || "–"}</td>
              <td className="num muted">{ago(g.last)}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {truncated && <div className="small muted foot-note">Grouped from the latest 500 failed calls.</div>}
    </div>
  );
}

const kindLabel: Record<CatalogItemKind, string> = {
  [CatalogItemKind.UNSPECIFIED]: "",
  [CatalogItemKind.TOOL]: "tool",
  [CatalogItemKind.PROMPT]: "prompt",
  [CatalogItemKind.RESOURCE]: "resource",
};
