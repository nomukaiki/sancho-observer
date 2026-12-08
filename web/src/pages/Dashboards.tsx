import { useMemo, useState } from "react";
import { analyticsApi, dashboardsApi, fromDate, serversApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import { navigate } from "../router";
import { Card, CopyButton, ErrorNotice, StatusBadge } from "../components/ui";
import { BarList } from "../components/BarList";
import { UNIDENTIFIED, UNIDENTIFIED_HINT } from "../clients";
import { LineChart } from "../components/LineChart";
import { RANGES, RangePicker } from "../filters";
import { seriesColor } from "../colors";
import { ago, bytes, ms, num, pct, short, time } from "../format";
import { Dimension, type Stats, type TimeRange } from "../gen/sancho/monitor/v1/analytics_pb";
import { Metric, WidgetType, type Dashboard, type Widget } from "../gen/sancho/monitor/v1/dashboards_pb";

const mcpURL = `${window.location.origin}/mcp`;

export function Dashboards() {
  const list = useAsync(() => dashboardsApi.listDashboards({}), []);
  const servers = useAsync(() => serversApi.listServers({}), []);
  const [name, setName] = useState("");
  const [serverId, setServerId] = useState("");
  const [error, setError] = useState<unknown>();

  const create = async (e: React.FormEvent) => {
    e.preventDefault();
    setError(undefined);
    try {
      const res = await dashboardsApi.createDashboard({ dashboard: { name, serverId } });
      navigate(`/dashboards/${res.dashboard!.id}`);
    } catch (err) {
      setError(err);
    }
  };

  return (
    <main className="fluid">
      <div className="page-head">
        <h1>Dashboards</h1>
        <span className="sub">{list.data ? `${list.data.dashboards.length} dashboards` : ""}</span>
      </div>
      <div className="stack">
        <ErrorNotice error={list.error} />
        <Card flush>
          {list.data && list.data.dashboards.length === 0 ? (
            <div className="empty">No dashboards yet. Create one below, or ask your agent to build one.</div>
          ) : (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>Name</th>
                    <th>Description</th>
                    <th>Updated</th>
                  </tr>
                </thead>
                <tbody>
                  {list.data?.dashboards.map((d) => (
                    <tr key={d.id} className="clickable" onClick={() => navigate(`/dashboards/${d.id}`)}>
                      <td><a href={`#/dashboards/${d.id}`}>{d.name}</a></td>
                      <td className="muted">{d.description}</td>
                      <td className="muted">{ago(toDate(d.updateTime))}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </Card>
        <div className="grid cols-2">
          <Card title="New dashboard">
            <form className="form" onSubmit={create}>
              <label className="field">
                Name
                <input value={name} onChange={(e) => setName(e.target.value)} required maxLength={200} />
              </label>
              <label className="field">
                MCP server
                <select value={serverId} onChange={(e) => setServerId(e.target.value)}>
                  <option value="">Choose later</option>
                  {servers.data?.servers.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}
                </select>
              </label>
              <ErrorNotice error={error} />
              <div className="row"><button className="primary" type="submit">Create</button></div>
            </form>
          </Card>
          <ConnectAgent />
        </div>
      </div>
    </main>
  );
}

function ConnectAgent() {
  return (
    <Card title="Build dashboards with your agent">
      <p className="muted" style={{ marginTop: 0 }}>
        Add Sancho as a remote MCP server in Claude, Claude Code or any MCP client. You sign in with the
        same account as this app, then ask things like “which tools fail most this week?” or “make a
        dashboard of latency per tool”.
      </p>
      <div className="secret"><code>{mcpURL}</code><CopyButton text={mcpURL} /></div>
      <pre className="block small" style={{ marginTop: 12 }}>{`claude mcp add --transport http sancho ${mcpURL}`}</pre>
    </Card>
  );
}

export function DashboardView({ id }: { id: string }) {
  const res = useAsync(() => dashboardsApi.getDashboard({ id }), [id]);
  const d = res.data?.dashboard;
  const [rangeSecs, setRangeSecs] = useState<number | null>(null);
  const [tick, setTick] = useState(0);
  const secs = rangeSecs ?? d?.rangeSeconds ?? 86400;

  const range = useMemo(() => {
    const end = new Date();
    return { start: fromDate(new Date(end.getTime() - secs * 1000)), end: fromDate(end) } as TimeRange;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [secs, tick]);

  const save = async (next: Dashboard) => {
    await dashboardsApi.updateDashboard({ dashboard: next });
    res.reload();
  };

  return (
    <main className="fluid">
      <div className="page-head">
        <a href="#/dashboards" className="muted">Dashboards</a>
        <span className="muted">/</span>
        <h1>{d?.name ?? "…"}</h1>
        {d?.description && <span className="sub">{d.description}</span>}
        <div style={{ flex: 1 }} />
        {d && (
          <button
            className="danger"
            onClick={async () => {
              if (!confirm(`Delete dashboard “${d.name}”? This cannot be undone.`)) return;
              await dashboardsApi.deleteDashboard({ id: d.id });
              navigate("/dashboards");
            }}
          >
            Delete
          </button>
        )}
      </div>
      <div className="stack">
        <ErrorNotice error={res.error} />
        <div className="row">
          <RangePicker value={secs} onChange={setRangeSecs} />
          {!RANGES.some(([, s]) => s === secs) && <span className="muted small">custom range</span>}
          <button onClick={() => { setTick((t) => t + 1); res.reload(); }}>Refresh</button>
          {d && <span className="muted small">version {String(d.version)} · updated {ago(toDate(d.updateTime))}</span>}
        </div>
        {d && d.widgets.length === 0 && (
          <div className="grid cols-2">
            <Card><div className="empty">This dashboard has no widgets yet.</div></Card>
            <ConnectAgent />
          </div>
        )}
        {d && (
          <div className="dash-grid">
            {d.widgets.map((w) => (
              <div key={w.id} style={{ gridColumn: `span ${w.width || 6}` }} className="dash-cell">
                <WidgetCard
                  widget={w}
                  serverId={w.serverId || d.serverId}
                  range={range}
                  onRemove={() => save({ ...d, widgets: d.widgets.filter((x) => x.id !== w.id) })}
                />
              </div>
            ))}
          </div>
        )}
      </div>
    </main>
  );
}

const metricLabel: Record<Metric, string> = {
  [Metric.UNSPECIFIED]: "Calls",
  [Metric.CALLS]: "Calls",
  [Metric.ERRORS]: "Errors",
  [Metric.ERROR_RATE]: "Error rate",
  [Metric.LATENCY_P50]: "Latency p50",
  [Metric.LATENCY_P95]: "Latency p95",
  [Metric.LATENCY_P99]: "Latency p99",
  [Metric.LATENCY_AVG]: "Average latency",
  [Metric.REQUEST_BYTES]: "Request bytes",
  [Metric.RESPONSE_BYTES]: "Response bytes",
  [Metric.DISTINCT_CLIENTS]: "Distinct clients",
  [Metric.DISTINCT_TARGETS]: "Distinct tools & targets",
  [Metric.TOOL_CALLS]: "Tool calls",
};

function statValue(s: Stats | undefined, m: Metric): number {
  if (!s) return 0;
  switch (m) {
    case Metric.ERRORS: return Number(s.errors);
    case Metric.ERROR_RATE: return s.errorRate;
    case Metric.LATENCY_P50: return s.p50Ms;
    case Metric.LATENCY_P95: return s.p95Ms;
    case Metric.LATENCY_P99: return s.p99Ms;
    case Metric.LATENCY_AVG: return s.avgMs;
    case Metric.REQUEST_BYTES: return Number(s.requestBytes);
    case Metric.RESPONSE_BYTES: return Number(s.responseBytes);
    default: return Number(s.calls);
  }
}

function formatMetric(m: Metric): (v: number) => string {
  switch (m) {
    case Metric.ERROR_RATE: return pct;
    case Metric.LATENCY_P50: case Metric.LATENCY_P95: case Metric.LATENCY_P99: case Metric.LATENCY_AVG: return ms;
    case Metric.REQUEST_BYTES: case Metric.RESPONSE_BYTES: return bytes;
    default: return short;
  }
}

const isLatency = (m: Metric) => [Metric.LATENCY_P50, Metric.LATENCY_P95, Metric.LATENCY_P99, Metric.LATENCY_AVG].includes(m);

function defaultTitle(w: Widget): string {
  switch (w.type) {
    case WidgetType.TRANSITIONS: return "Tool sequences";
    case WidgetType.CATALOG: return "Catalog usage";
    case WidgetType.EVENTS: return "Latest events";
    default: return metricLabel[w.metric];
  }
}

function WidgetCard({ widget: w, serverId, range, onRemove }: { widget: Widget; serverId: string; range: TimeRange; onRemove: () => void }) {
  return (
    <section className="card dash-widget">
      <div className="card-head">
        <h2>{w.title || defaultTitle(w)}</h2>
        <button className="link small" aria-label="Remove widget" title="Remove widget" onClick={onRemove}>Remove</button>
      </div>
      {!serverId ? <div className="empty">No MCP server selected for this widget.</div> : <WidgetBody w={w} serverId={serverId} range={range} />}
    </section>
  );
}

function WidgetBody({ w, serverId, range }: { w: Widget; serverId: string; range: TimeRange }) {
  const deps = [serverId, range, w];
  const base = { serverId, range, filters: w.filters };
  const data = useAsync(async () => {
    switch (w.type) {
      case WidgetType.STAT: return { stat: await analyticsApi.getOverview(base) };
      case WidgetType.TIME_SERIES: return { series: await analyticsApi.getTimeSeries({ ...base, groupBy: w.dimension, limit: w.limit || 6 }) };
      case WidgetType.BREAKDOWN: return { breakdown: await analyticsApi.getBreakdown({ ...base, dimension: w.dimension, limit: w.limit || 10 }) };
      case WidgetType.TRANSITIONS: return { transitions: await analyticsApi.getToolTransitions({ serverId, range, limit: w.limit || 12 }) };
      case WidgetType.CATALOG: return { catalog: await analyticsApi.getCatalogUsage({ serverId, range }) };
      case WidgetType.EVENTS: return { events: await analyticsApi.listEvents({ ...base, pageSize: w.limit || 20 }) };
      default: return {};
    }
  }, deps);
  if (data.error) return <ErrorNotice error={data.error} />;
  const r = data.data;
  if (!r) return <div className="empty">Loading…</div>;

  if (r.stat) {
    const o = r.stat;
    let value: string;
    switch (w.metric) {
      case Metric.DISTINCT_CLIENTS: value = num(o.distinctClients); break;
      case Metric.DISTINCT_TARGETS: value = num(o.distinctTargets); break;
      case Metric.TOOL_CALLS: value = num(o.toolCalls); break;
      default: value = Number(o.stats?.calls ?? 0) || !isLatency(w.metric) ? formatMetric(w.metric)(statValue(o.stats, w.metric)) : "–";
    }
    return (
      <div className="dash-stat">
        <div className="value">{value}</div>
        <div className="foot">{num(o.stats?.calls ?? 0)} requests in range</div>
      </div>
    );
  }
  if (r.series) {
    const series = r.series.series;
    const times = series[0]?.points.map((p) => toDate(p.time)!) ?? [];
    return (
      <LineChart
        title={`${metricLabel[w.metric]} over time`}
        times={times}
        format={formatMetric(w.metric)}
        series={series.map((s) => ({
          key: s.key,
          label: s.key || (w.dimension === Dimension.CLIENT_NAME ? UNIDENTIFIED : w.dimension ? "(none)" : metricLabel[w.metric]),
          color: seriesColor(`dash-${w.id}`, s.key),
          values: s.points.map((p) => (isLatency(w.metric) && !Number(p.stats?.calls ?? 0) ? null : statValue(p.stats, w.metric))),
        }))}
      />
    );
  }
  if (r.breakdown) {
    const rows = [...r.breakdown.rows].sort((a, b) => statValue(b.stats, w.metric) - statValue(a.stats, w.metric));
    return <div className="flush-body"><BarList
          keyLabel="Value"
          rows={rows}
          {...(w.dimension === Dimension.CLIENT_NAME ? { noneLabel: UNIDENTIFIED, noneHint: UNIDENTIFIED_HINT } : {})}
        /></div>;
  }
  if (r.transitions) {
    return (
      <div className="table-wrap flush-body">
        <table>
          <thead><tr><th>After</th><th>Next call</th><th className="num">Times</th></tr></thead>
          <tbody>
            {r.transitions.transitions.map((t) => (
              <tr key={`${t.from}->${t.to}`}>
                <td>{t.from || <span className="muted">(session start)</span>}</td><td>{t.to}</td><td className="num">{num(t.count)}</td>
              </tr>
            ))}
          </tbody>
        </table>
        {r.transitions.transitions.length === 0 && <div className="empty">No sessions with tool calls</div>}
      </div>
    );
  }
  if (r.catalog) {
    const items = r.catalog.items.slice(0, w.limit || 50);
    return (
      <div className="table-wrap flush-body">
        <table>
          <thead><tr><th>Name</th><th className="num">Calls</th><th>State</th></tr></thead>
          <tbody>
            {items.map((i) => {
              const calls = Number(i.stats?.calls ?? 0);
              return (
                <tr key={`${i.kind}-${i.name}`}>
                  <td title={i.description}>{i.name}</td>
                  <td className="num">{num(calls)}</td>
                  <td>{!i.inCatalog ? <span className="badge warning">not in catalog</span> : calls === 0 ? <span className="badge neutral">never called</span> : <span className="badge good">used</span>}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
        {items.length === 0 && <div className="empty">No catalog data</div>}
      </div>
    );
  }
  if (r.events) {
    return (
      <div className="table-wrap flush-body">
        <table>
          <thead><tr><th>Time</th><th>Call</th><th>Status</th><th className="num">Duration</th></tr></thead>
          <tbody>
            {r.events.events.map((e) => (
              <tr key={e.eventId}>
                <td className="muted">{time(toDate(e.time))}</td>
                <td>{e.method}{e.target && <> · {e.target}</>}</td>
                <td><StatusBadge status={e.status} /></td>
                <td className="num">{ms(e.durationMs)}</td>
              </tr>
            ))}
          </tbody>
        </table>
        {r.events.events.length === 0 && <div className="empty">No events in range</div>}
      </div>
    );
  }
  return <div className="empty">Unsupported widget</div>;
}
