import { useMemo, useState } from "react";
import { analyticsApi, fromDate, toDate } from "../api";
import { useAsync } from "../useAsync";
import { CatalogItemKind, Dimension } from "../gen/sancho/monitor/v1/analytics_pb";
import { BarList } from "../components/BarList";
import { LineChart } from "../components/LineChart";
import { Card, ErrorNotice, StatTile } from "../components/ui";
import { FilterChips, RangePicker, withFilter, type FilterInit } from "../filters";
import { seriesColor } from "../colors";
import { UNIDENTIFIED, UNIDENTIFIED_HINT } from "../clients";
import { ms, num, pct, short } from "../format";

export function Overview({ serverId }: { serverId: string }) {
  const [rangeSecs, setRangeSecs] = useState(86400);
  const [filters, setFilters] = useState<FilterInit[]>([]);
  const [tick, setTick] = useState(0); // manual refresh

  const range = useMemo(() => {
    const end = new Date();
    return { start: fromDate(new Date(end.getTime() - rangeSecs * 1000)), end: fromDate(end) };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rangeSecs, tick]);
  const base = { serverId, range, filters };
  const deps = [serverId, range, filters];

  const overview = useAsync(() => analyticsApi.getOverview(base), deps);
  const byClient = useAsync(
    () => analyticsApi.getTimeSeries({ ...base, groupBy: Dimension.CLIENT_NAME, limit: 6 }),
    deps,
  );
  const total = useAsync(() => analyticsApi.getTimeSeries(base), deps);
  const tools = useAsync(
    () => analyticsApi.getBreakdown({ ...base, dimension: Dimension.TARGET, limit: 15,
      filters: withFilter(filters, Dimension.METHOD, "tools/call") }),
    deps,
  );
  const clients = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.CLIENT_NAME, limit: 10 }), deps);
  const methods = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.METHOD, limit: 10 }), deps);
  const protocols = useAsync(() => analyticsApi.getBreakdown({ ...base, dimension: Dimension.PROTOCOL_VERSION, limit: 10 }), deps);
  const catalog = useAsync(() => analyticsApi.getCatalogUsage({ serverId, range }), [serverId, range]);
  const transitions = useAsync(() => analyticsApi.getToolTransitions({ serverId, range, limit: 12 }), [serverId, range]);

  const o = overview.data;
  const st = o?.stats;
  const add = (d: Dimension) => (v: string) => setFilters((f) => withFilter(f, d, v));

  const clientChart = useMemo(() => {
    const series = byClient.data?.series ?? [];
    const times = series[0]?.points.map((p) => toDate(p.time)!) ?? [];
    return {
      times,
      series: series.map((s) => ({
        key: s.key,
        label: s.key || UNIDENTIFIED,
        color: seriesColor("client", s.key),
        values: s.points.map((p) => Number(p.stats?.calls ?? 0)),
      })),
    };
  }, [byClient.data]);

  const latencyChart = useMemo(() => {
    const s = total.data?.series[0];
    const times = s?.points.map((p) => toDate(p.time)!) ?? [];
    return {
      times,
      series: s
        ? [
            { key: "p50", label: "p50", color: "var(--series-1)", values: s.points.map((p) => (Number(p.stats?.calls ?? 0) ? p.stats!.p50Ms : null)) },
            { key: "p95", label: "p95", color: "var(--series-2)", values: s.points.map((p) => (Number(p.stats?.calls ?? 0) ? p.stats!.p95Ms : null)) },
          ]
        : [],
    };
  }, [total.data]);

  const unused = catalog.data?.items.filter((i) => i.inCatalog && Number(i.stats?.calls ?? 0) === 0) ?? [];
  const step = byClient.data?.stepSeconds ?? 60;

  return (
    <div className="stack">
      <div className="row">
        <RangePicker value={rangeSecs} onChange={setRangeSecs} />
        <button onClick={() => setTick((t) => t + 1)}>Refresh</button>
        <FilterChips filters={filters} onChange={setFilters} />
      </div>
      <ErrorNotice error={overview.error} />

      <div className="grid tiles">
        <StatTile label="Requests" value={st ? short(st.calls) : "…"} foot={st ? `${num(o!.toolCalls)} tool calls` : undefined} />
        <StatTile label="Error rate" value={st ? (st.calls ? pct(st.errorRate) : "–") : "…"} foot={st ? `${num(st.errors)} errors` : undefined} />
        <StatTile label="Latency p95" value={st ? ms(st.p95Ms) : "…"} foot={st ? `p50 ${ms(st.p50Ms)}` : undefined} />
        <StatTile label="Clients" value={o ? num(o.distinctClients) : "…"} foot="distinct agents" />
        <StatTile label="Tools & targets" value={o ? num(o.distinctTargets) : "…"} foot={unused.length ? `${unused.length} never called` : "used in range"} />
        {st && (st.activeUsers > 0n || st.activeAccounts > 0n) && (
          <StatTile label="Active users" value={num(st.activeUsers)} foot={`${num(st.activeAccounts)} accounts · set by the server`} />
        )}
        <StatTile label="Input required" value={o ? num(o.inputRequired) : "…"} foot="elicitation round-trips" />
      </div>

      <div className="grid cols-2">
        <Card title="Requests by client" hint={`per ${step >= 3600 ? `${step / 3600}h` : `${step / 60}m`}`}>
          <ErrorNotice error={byClient.error} />
          <LineChart title="Requests over time by client" times={clientChart.times} series={clientChart.series} format={(v) => short(v)} />
        </Card>
        <Card title="Latency" hint="all requests">
          <ErrorNotice error={total.error} />
          <LineChart title="Latency p50 and p95 over time" times={latencyChart.times} series={latencyChart.series} format={ms} />
        </Card>
      </div>

      <div className="grid cols-2">
        <Card title="Tools" hint="tools/call · click to filter" flush>
          <BarList keyLabel="Tool" rows={tools.data?.rows ?? []} onSelect={add(Dimension.TARGET)} empty="No tool calls in range" />
        </Card>
        <Card title="Clients" hint="click to filter" flush>
          <BarList
            keyLabel="Client"
            rows={clients.data?.rows ?? []}
            onSelect={add(Dimension.CLIENT_NAME)}
            noneLabel={UNIDENTIFIED}
            noneHint={UNIDENTIFIED_HINT}
          />
        </Card>
        <Card title="Methods" flush>
          <BarList keyLabel="Method" rows={methods.data?.rows ?? []} onSelect={add(Dimension.METHOD)} />
        </Card>
        <Card title="Protocol versions" flush>
          <BarList keyLabel="Protocol" rows={protocols.data?.rows ?? []} onSelect={add(Dimension.PROTOCOL_VERSION)} />
        </Card>
      </div>

      <div className="grid cols-2">
        <Card
          title="Catalog usage"
          hint={catalog.data?.catalogTime ? `catalog ${catalog.data.catalogHash} · ${toDate(catalog.data.catalogTime)?.toLocaleDateString()}` : "no catalog snapshot received"}
          flush
        >
          <ErrorNotice error={catalog.error} />
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Kind</th>
                  <th>Name</th>
                  <th className="num">Calls</th>
                  <th>State</th>
                </tr>
              </thead>
              <tbody>
                {catalog.data?.items.map((i) => {
                  const calls = Number(i.stats?.calls ?? 0);
                  return (
                    <tr key={`${i.kind}-${i.name}`}>
                      <td className="muted">{kindLabel[i.kind]}</td>
                      <td title={i.description}>{i.name}</td>
                      <td className="num">{num(calls)}</td>
                      <td>
                        {!i.inCatalog ? (
                          <span className="badge warning">not in catalog</span>
                        ) : calls === 0 ? (
                          <span className="badge neutral">never called</span>
                        ) : (
                          <span className="badge good">used</span>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
            {catalog.data && catalog.data.items.length === 0 && <div className="empty">No catalog data</div>}
          </div>
        </Card>
        <Card title="Tool sequences" hint="what agents call next, within a session" flush>
          <ErrorNotice error={transitions.error} />
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>After</th>
                  <th>Next call</th>
                  <th className="num">Times</th>
                </tr>
              </thead>
              <tbody>
                {transitions.data?.transitions.map((t) => (
                  <tr key={`${t.from}->${t.to}`}>
                    <td>{t.from || <span className="muted">(session start)</span>}</td>
                    <td>{t.to}</td>
                    <td className="num">{num(t.count)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            {transitions.data && transitions.data.transitions.length === 0 && <div className="empty">No sessions with tool calls</div>}
          </div>
        </Card>
      </div>
    </div>
  );
}

const kindLabel: Record<CatalogItemKind, string> = {
  [CatalogItemKind.UNSPECIFIED]: "",
  [CatalogItemKind.TOOL]: "tool",
  [CatalogItemKind.PROMPT]: "prompt",
  [CatalogItemKind.RESOURCE]: "resource",
};
