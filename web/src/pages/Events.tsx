import { Fragment, useEffect, useState } from "react";
import { analyticsApi, fromDate, toDate } from "../api";
import { Dimension, type Event } from "../gen/sancho/monitor/v1/analytics_pb";
import { Card, ErrorNotice, StatusBadge } from "../components/ui";
import { FilterChips, RangePicker, withFilter, type FilterInit } from "../filters";
import { bytes, dateTime, ms, transportLabel } from "../format";
import { ClientName } from "../clients";
import { CapabilityList, EventFeedbackList } from "../capabilities";

export function Events({ serverId }: { serverId: string }) {
  const [rangeSecs, setRangeSecs] = useState(86400);
  const [filters, setFilters] = useState<FilterInit[]>([]);
  const [events, setEvents] = useState<Event[]>([]);
  const [next, setNext] = useState("");
  const [error, setError] = useState<unknown>();
  const [loading, setLoading] = useState(false);
  const [open, setOpen] = useState<string | null>(null);
  const [range, setRange] = useState(() => mkRange(86400));

  useEffect(() => setRange(mkRange(rangeSecs)), [rangeSecs, filters]);

  const load = async (pageToken: string) => {
    setLoading(true);
    setError(undefined);
    try {
      const r = await analyticsApi.listEvents({ serverId, range, filters, pageSize: 50, pageToken });
      setEvents((prev) => (pageToken ? [...prev, ...r.events] : r.events));
      setNext(r.nextPageToken);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
    }
  };
  // eslint-disable-next-line react-hooks/exhaustive-deps
  useEffect(() => { load(""); }, [serverId, range]);

  const add = (d: Dimension, v: string) => setFilters((f) => withFilter(f, d, v));

  return (
    <div className="stack">
      <div className="row">
        <RangePicker value={rangeSecs} onChange={setRangeSecs} />
        <select
          aria-label="Status filter"
          value={filters.find((f) => f.dimension === Dimension.STATUS)?.values[0] ?? ""}
          onChange={(e) =>
            setFilters((f) => (e.target.value ? withFilter(f, Dimension.STATUS, e.target.value) : f.filter((x) => x.dimension !== Dimension.STATUS)))
          }
        >
          <option value="">Any status</option>
          {["ok", "tool_error", "protocol_error", "input_required", "cancelled", "timeout"].map((s) => (
            <option key={s} value={s}>{s.replace("_", " ")}</option>
          ))}
        </select>
        <FilterChips filters={filters.filter((f) => f.dimension !== Dimension.STATUS)} onChange={(f) => setFilters([...f, ...filters.filter((x) => x.dimension === Dimension.STATUS)])} />
      </div>
      <ErrorNotice error={error} />
      <Card flush>
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Time</th>
                <th>Method</th>
                <th>Target</th>
                <th>Client</th>
                <th>Status</th>
                <th className="num">Duration</th>
              </tr>
            </thead>
            <tbody>
              {events.map((ev) => (
                <Fragment key={ev.eventId}>
                  <tr className="clickable" onClick={() => setOpen(open === ev.eventId ? null : ev.eventId)}>
                    <td className="mono">{dateTime(toDate(ev.time))}</td>
                    <td className="mono">{ev.method}</td>
                    <td>{ev.target || <span className="muted">–</span>}</td>
                    <td><ClientName name={ev.client?.name} inferred={ev.clientInferred} /></td>
                    <td><StatusBadge status={ev.status} /></td>
                    <td className="num">{ms(ev.durationMs)}</td>
                  </tr>
                  {open === ev.eventId && (
                    <tr>
                      <td colSpan={6}>
                        <EventDetail ev={ev} onFilter={add} />
                      </td>
                    </tr>
                  )}
                </Fragment>
              ))}
            </tbody>
          </table>
          {!loading && events.length === 0 && <div className="empty">No events match</div>}
        </div>
      </Card>
      <div className="row">
        {next && (
          <button onClick={() => load(next)} disabled={loading}>
            {loading ? "Loading…" : "Load more"}
          </button>
        )}
        <span className="muted small">{events.length} shown</span>
      </div>
    </div>
  );
}

function mkRange(secs: number) {
  const end = new Date();
  return { start: fromDate(new Date(end.getTime() - secs * 1000)), end: fromDate(end) };
}

function EventDetail({ ev, onFilter }: { ev: Event; onFilter: (d: Dimension, v: string) => void }) {
  const rows: [string, React.ReactNode][] = [
    ["Event id", <code>{ev.eventId}</code>],
    ["Client", <><ClientName name={ev.client?.name} inferred={ev.clientInferred} /> {ev.client?.version} {ev.client?.name && <button className="link small" onClick={() => onFilter(Dimension.CLIENT_NAME, ev.client!.name)}>filter</button>}</>],
    ["Protocol / transport", `${ev.protocolVersion || "–"} · ${transportLabel[ev.transport]}`],
    ["User-Agent", <code>{ev.userAgent || "–"}</code>],
    ["Session", <code>{ev.sessionKey || "–"}</code>],
    ["Trace", <code>{ev.traceId || "–"}</code>],
    ["Sizes", `request ${bytes(ev.requestBytes)} · response ${bytes(ev.responseBytes)}`],
    ["Server", `${ev.serverVersion || "–"} · instance ${ev.instanceId || "–"}`],
    ["Received", dateTime(toDate(ev.ingestTime))],
  ];
  if (ev.errorMessage || ev.errorCode !== undefined) rows.push(["Error", `${ev.errorCode ?? ""} ${ev.errorMessage}`]);
  if (ev.userId || ev.accountId) {
    rows.push(["User / account", <>
      <code>{ev.userId || "–"}</code> {ev.userId && <button className="link small" onClick={() => onFilter(Dimension.USER, ev.userId)}>filter</button>}
      {" · "}<code>{ev.accountId || "–"}</code> {ev.accountId && <button className="link small" onClick={() => onFilter(Dimension.ACCOUNT, ev.accountId)}>filter</button>}
    </>]);
  }
  if (Object.keys(ev.traits).length) rows.push(["Traits", <code>{JSON.stringify(ev.traits)}</code>]);
  if (Object.keys(ev.attributes).length) rows.push(["Attributes", <code>{JSON.stringify(ev.attributes)}</code>]);
  rows.push(["Client capabilities", <CapabilityList keys={ev.clientCapabilities} known={ev.clientCapabilitiesKnown} />]);
  if (ev.feedback.length) rows.push(["Feedback", <EventFeedbackList items={ev.feedback} />]);
  return (
    <div className="stack" style={{ gap: 8 }}>
      <table>
        <tbody>
          {rows.map(([k, v]) => (
            <tr key={k}>
              <td className="muted" style={{ width: 180 }}>{k}</td>
              <td>{v}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {ev.argumentsJson && <><h3>Arguments</h3><pre className="block">{pretty(ev.argumentsJson)}</pre></>}
      {ev.resultJson && <><h3>Result</h3><pre className="block">{pretty(ev.resultJson)}</pre></>}
    </div>
  );
}

function pretty(s: string) {
  try {
    return JSON.stringify(JSON.parse(s), null, 2);
  } catch {
    return s;
  }
}
