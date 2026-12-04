import { useMemo, useState } from "react";
import { analyticsApi, fromDate, toDate } from "../api";
import { useAsync } from "../useAsync";
import { useRoute } from "../router";
import {
  Dimension,
  SessionKeyKind,
  SessionOutcome,
  SessionSignal,
  type SessionOutcomeCounts,
  type SessionSummary,
} from "../gen/sancho/monitor/v1/analytics_pb";
import { Card, ErrorNotice, StatTile, StatusBadge } from "../components/ui";
import { OutcomeBars, type OutcomePart } from "../components/OutcomeBars";
import { FilterChips, RangePicker, withFilter, type FilterInit } from "../filters";
import { ClientName, UNIDENTIFIED } from "../clients";
import { dateTime, ms, num, pct } from "../format";

// Session outcomes (ADR 0014). Outcomes are state-like, so they use the status colors and
// always carry a text label.
const OUTCOMES: { outcome: SessionOutcome; key: keyof Omit<SessionOutcomeCounts, "$typeName" | "$unknown" | "sessions">; label: string; color: string; tone: string; hint: string }[] = [
  { outcome: SessionOutcome.CLEAN, key: "clean", label: "Clean", color: "var(--good)", tone: "good", hint: "no failures, or recovered without struggling" },
  { outcome: SessionOutcome.STRUGGLING, key: "struggling", label: "Struggling", color: "var(--warning)", tone: "warning", hint: "repeated failures, loops or many calls for few tools" },
  { outcome: SessionOutcome.ABANDONED, key: "abandoned", label: "Abandoned", color: "var(--critical)", tone: "critical", hint: "ended right after a failure, timeout or cancellation" },
  { outcome: SessionOutcome.ONGOING, key: "ongoing", label: "Ongoing", color: "var(--series-other)", tone: "neutral", hint: "still within the idle window" },
];
const PARTS: OutcomePart[] = OUTCOMES.map((o) => ({ key: o.key, label: o.label, color: o.color }));

const SIGNAL_LABEL: Record<SessionSignal, string> = {
  [SessionSignal.UNSPECIFIED]: "",
  [SessionSignal.REPEATED_FAILURES]: "repeated failures",
  [SessionSignal.LOOP]: "loop",
  [SessionSignal.LOW_DIVERSITY]: "few tools, many calls",
  [SessionSignal.RECOVERED]: "recovered",
  [SessionSignal.ENDED_ON_FAILURE]: "ended on failure",
};

const KIND_PATH: Record<SessionKeyKind, string> = {
  [SessionKeyKind.UNSPECIFIED]: "",
  [SessionKeyKind.SESSION_KEY]: "session",
  [SessionKeyKind.TRACE]: "trace",
  [SessionKeyKind.INSTANCE]: "instance",
};

export function sessionHref(serverId: string, s: SessionSummary): string {
  const r = s.ref!;
  return `#/servers/${serverId}/sessions/${KIND_PATH[r.kind]}/${encodeURIComponent(r.key)}/${toDate(r.start)!.getTime()}/${toDate(r.end)!.getTime()}`;
}

/** Sessions tab: the overview, or one session's events at #/servers/<id>/sessions/<kind>/<key>/<startMs>/<endMs>. */
export function Sessions({ serverId }: { serverId: string }) {
  const route = useRoute();
  const [kind, key, start, end] = route.slice(3);
  if (kind && key && start && end) {
    return <SessionEvents serverId={serverId} kind={kind} sessionKey={decodeURIComponent(key)} start={Number(start)} end={Number(end)} />;
  }
  return <SessionOverview serverId={serverId} />;
}

function OutcomeBadge({ outcome }: { outcome: SessionOutcome }) {
  const o = OUTCOMES.find((x) => x.outcome === outcome);
  return <span className={`badge ${o?.tone ?? "neutral"}`} title={o?.hint}>{o?.label.toLowerCase() ?? "unknown"}</span>;
}

/** Shares of ended sessions. */
function shares(c?: SessionOutcomeCounts) {
  const ended = Number(c?.sessions ?? 0n) - Number(c?.ongoing ?? 0n);
  const share = (v?: bigint) => (ended > 0 ? Number(v ?? 0n) / ended : 0);
  return { ended, clean: share(c?.clean), struggling: share(c?.struggling), abandoned: share(c?.abandoned) };
}

/** A thin 100 % bar of the ended outcomes, with labels next to it. */
function MixBar({ c }: { c?: SessionOutcomeCounts }) {
  const s = shares(c);
  if (s.ended === 0) return <span className="muted">–</span>;
  const parts = [
    { v: s.clean, color: "var(--good)", label: "clean" },
    { v: s.struggling, color: "var(--warning)", label: "struggling" },
    { v: s.abandoned, color: "var(--critical)", label: "abandoned" },
  ];
  return (
    <div style={{ display: "flex", gap: 2, height: 8, minWidth: 80 }} title={parts.map((p) => `${p.label} ${pct(p.v)}`).join(" · ")}>
      {parts.map((p) => (p.v > 0 ? <div key={p.label} style={{ flex: p.v, background: p.color, borderRadius: 2 }} /> : null))}
    </div>
  );
}

function SessionOverview({ serverId }: { serverId: string }) {
  const [rangeSecs, setRangeSecs] = useState(86400);
  const [filters, setFilters] = useState<FilterInit[]>([]);
  const [outcome, setOutcome] = useState<SessionOutcome | 0>(SessionOutcome.ABANDONED);
  const [tool, setTool] = useState("");
  const [tick, setTick] = useState(0);
  const range = useMemo(() => {
    const end = new Date();
    return { start: fromDate(new Date(end.getTime() - rangeSecs * 1000)), end: fromDate(end) };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rangeSecs, tick]);

  const out = useAsync(() => analyticsApi.getSessionOutcomes({ serverId, range, filters, limit: 10 }), [serverId, range, filters]);
  const list = useAsync(
    () => analyticsApi.listSessions({ serverId, range, filters, outcomes: outcome ? [outcome] : [], tool, limit: 50 }),
    [serverId, range, filters, outcome, tool],
  );

  const d = out.data;
  const t = d?.totals;
  const s = shares(t?.outcomes);
  const bars = useMemo(
    () => (d?.series ?? []).map((b) => ({ time: toDate(b.time)!, values: OUTCOMES.map((o) => Number(b.outcomes?.[o.key] ?? 0n)) })),
    [d],
  );
  const step = d?.stepSeconds ?? 3600;

  return (
    <div className="stack">
      <div className="row">
        <RangePicker value={rangeSecs} onChange={setRangeSecs} />
        <button onClick={() => setTick((x) => x + 1)}>Refresh</button>
        <FilterChips filters={filters} onChange={setFilters} />
      </div>
      <ErrorNotice error={out.error} />
      {d && (d.truncated || d.ungroupedCalls > 0n) && (
        <div className="notice">
          {d.truncated && "This range has more calls than are analysed at once; numbers cover part of the sessions. "}
          {d.ungroupedCalls > 0n &&
            `${num(d.ungroupedCalls)} calls had no session key, trace id or stdio instance and are not in any session.`}
        </div>
      )}

      <div className="grid tiles">
        <StatTile label="Sessions" value={t ? num(t.outcomes?.sessions ?? 0n) : "…"} foot={t ? `${num(t.outcomes?.ongoing ?? 0n)} ongoing` : undefined} />
        <StatTile label="Clean" value={t ? (s.ended ? pct(s.clean) : "–") : "…"} foot="of ended sessions" />
        <StatTile label="Struggling" value={t ? (s.ended ? pct(s.struggling) : "–") : "…"} foot={t ? `${num(t.outcomes?.struggling ?? 0n)} sessions` : undefined} />
        <StatTile label="Abandoned" value={t ? (s.ended ? pct(s.abandoned) : "–") : "…"} foot={t ? `${num(t.outcomes?.abandoned ?? 0n)} sessions` : undefined} />
        <StatTile label="Calls / session" value={t ? t.avgCalls.toFixed(1) : "…"} foot={t ? `p50 ${t.p50Calls} · p95 ${t.p95Calls}` : undefined} />
        <StatTile label="Duration" value={t ? ms(t.p50DurationMs) : "…"} foot={t ? `median · p95 ${ms(t.p95DurationMs)}` : undefined} />
      </div>

      <Card title="Outcome mix" hint={`sessions by start, per ${step >= 86400 ? `${step / 86400}d` : step >= 3600 ? `${step / 3600}h` : `${step / 60}m`} · idle window ${(d?.idleSeconds ?? 1800) / 60} min`}>
        <OutcomeBars title="Session outcomes over time" data={bars} parts={PARTS} />
      </Card>

      <div className="grid cols-2">
        <Card title="Tools ending sessions" hint="last call of the session · click to list" flush>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Tool</th>
                  <th className="num" title="Sessions abandoned right after this tool">Abandoned after</th>
                  <th className="num" title="Struggling or abandoned sessions where this tool failed repeatedly or looped">Struggled with</th>
                  <th className="num">Sessions</th>
                </tr>
              </thead>
              <tbody>
                {d?.byTool.map((r) => (
                  <tr
                    key={r.tool}
                    className="clickable"
                    title={`List abandoned sessions that called ${r.tool}`}
                    onClick={() => {
                      setTool(r.tool);
                      setOutcome(SessionOutcome.ABANDONED);
                    }}
                  >
                    <td>{r.tool || <span className="muted">(none)</span>}</td>
                    <td className="num">{num(r.ended?.abandoned ?? 0n)}</td>
                    <td className="num">{num(r.struggled)}</td>
                    <td className="num">{num(r.sessions)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            {d && d.byTool.length === 0 && <div className="empty">No sessions</div>}
          </div>
        </Card>
        <Card title="Clients" hint="outcomes of ended sessions · click to filter" flush>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Client</th>
                  <th>Mix</th>
                  <th className="num">Abandoned</th>
                  <th className="num">Sessions</th>
                  <th className="num">Calls / session</th>
                </tr>
              </thead>
              <tbody>
                {d?.byClient.map((r) => {
                  const cs = shares(r.stats?.outcomes);
                  return (
                    <tr key={r.key} className="clickable" onClick={() => setFilters((f) => withFilter(f, Dimension.CLIENT_NAME, r.key))}>
                      <td>{r.key || <span className="muted">{UNIDENTIFIED}</span>}</td>
                      <td style={{ width: "30%" }}><MixBar c={r.stats?.outcomes} /></td>
                      <td className="num">{cs.ended ? pct(cs.abandoned) : "–"}</td>
                      <td className="num">{num(r.stats?.outcomes?.sessions ?? 0n)}</td>
                      <td className="num">{(r.stats?.avgCalls ?? 0).toFixed(1)}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
            {d && d.byClient.length === 0 && <div className="empty">No sessions</div>}
          </div>
        </Card>
      </div>

      <Card
        title="Sessions"
        hint={list.data ? `${num(list.data.total)} matching · most recent first · click to see the events` : undefined}
        flush
      >
        <div className="row" style={{ padding: "12px 16px 0" }}>
          <select aria-label="Outcome" value={outcome} onChange={(e) => setOutcome(Number(e.target.value) as SessionOutcome)}>
            <option value={0}>Any outcome</option>
            {OUTCOMES.map((o) => (
              <option key={o.key} value={o.outcome}>{o.label}</option>
            ))}
          </select>
          {tool && (
            <span className="chip">
              Tool: <b>{tool}</b>
              <button aria-label="Remove tool filter" onClick={() => setTool("")}>×</button>
            </span>
          )}
        </div>
        <ErrorNotice error={list.error} />
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Last call</th>
                <th>Outcome</th>
                <th>Client</th>
                <th>Ended with</th>
                <th>Signals</th>
                <th className="num">Calls</th>
                <th className="num">Failures</th>
                <th className="num">Duration</th>
              </tr>
            </thead>
            <tbody>
              {list.data?.sessions.map((x) => (
                <tr key={`${x.ref?.kind}-${x.ref?.key}-${toDate(x.ref?.start)?.getTime()}`} className="clickable" onClick={() => (window.location.hash = sessionHref(serverId, x))}>
                  <td className="mono">{dateTime(toDate(x.ref?.end))}</td>
                  <td><OutcomeBadge outcome={x.outcome} /></td>
                  <td><ClientName name={x.client?.name} /></td>
                  <td>{x.lastTool} <StatusBadge status={x.lastStatus} /></td>
                  <td className="small muted">
                    {x.signals.map((g) => SIGNAL_LABEL[g]).filter(Boolean).join(", ")}
                    {x.struggleTool && <> · <b>{x.struggleTool}</b></>}
                  </td>
                  <td className="num">{num(x.calls)}</td>
                  <td className="num">{num(x.failures)}</td>
                  <td className="num">{ms(x.durationMs)}</td>
                </tr>
              ))}
            </tbody>
          </table>
          {list.data && list.data.sessions.length === 0 && <div className="empty">No sessions match</div>}
        </div>
      </Card>
    </div>
  );
}

const KIND_FROM_PATH: Record<string, SessionKeyKind> = {
  session: SessionKeyKind.SESSION_KEY,
  trace: SessionKeyKind.TRACE,
  instance: SessionKeyKind.INSTANCE,
};

const KIND_LABEL: Record<string, string> = { session: "Session key", trace: "Trace", instance: "stdio instance" };

function SessionEvents({ serverId, kind, sessionKey, start, end }: { serverId: string; kind: string; sessionKey: string; start: number; end: number }) {
  const ev = useAsync(
    () =>
      analyticsApi.listSessionEvents({
        serverId,
        ref: { kind: KIND_FROM_PATH[kind] ?? SessionKeyKind.UNSPECIFIED, key: sessionKey, start: fromDate(new Date(start)), end: fromDate(new Date(end)) },
      }),
    [serverId, kind, sessionKey, start, end],
  );
  const events = ev.data?.events ?? [];
  const t0 = events.length ? toDate(events[0].time)!.getTime() : start;
  return (
    <div className="stack">
      <div className="row">
        <a href={`#/servers/${serverId}/sessions`}>← All sessions</a>
        <span className="muted small">
          {KIND_LABEL[kind] ?? kind} <code>{sessionKey}</code> · {dateTime(new Date(start))} – {dateTime(new Date(end))}
        </span>
      </div>
      <ErrorNotice error={ev.error} />
      {ev.data?.truncated && <div className="notice">Only the first {events.length} events are shown.</div>}
      <Card flush>
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th className="num">#</th>
                <th className="num">+ time</th>
                <th>Method</th>
                <th>Target</th>
                <th>Status</th>
                <th>Error</th>
                <th className="num">Duration</th>
              </tr>
            </thead>
            <tbody>
              {events.map((e, i) => (
                <tr key={e.eventId}>
                  <td className="num muted">{i + 1}</td>
                  <td className="num mono">{offset(toDate(e.time)!.getTime() - t0)}</td>
                  <td className="mono">{e.method}</td>
                  <td>{e.target || <span className="muted">–</span>}</td>
                  <td><StatusBadge status={e.status} /></td>
                  <td className="small">{e.errorMessage}</td>
                  <td className="num">{ms(e.durationMs)}</td>
                </tr>
              ))}
            </tbody>
          </table>
          {!ev.loading && events.length === 0 && <div className="empty">No events found for this session (they may have expired)</div>}
        </div>
      </Card>
    </div>
  );
}

/** Time since the session's first event. */
function offset(d: number): string {
  return d <= 0 ? "0" : ms(d);
}
