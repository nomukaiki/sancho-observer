import { useMemo, useState } from "react";
import { fromDate, signalsApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import { Card, ErrorNotice, StatTile } from "../components/ui";
import { FilterChips, RangePicker, type FilterInit } from "../filters";
import { capabilityLabel, RatingBadge } from "../capabilities";
import { dateTime, num, pct } from "../format";

/** What clients support (capabilities) and how calls were rated (feedback), ADR 0015. */
export function Signals({ serverId }: { serverId: string }) {
  const [rangeSecs, setRangeSecs] = useState(7 * 86400);
  const [filters, setFilters] = useState<FilterInit[]>([]);
  const [rating, setRating] = useState("");
  const range = useMemo(() => {
    const end = new Date();
    return { start: fromDate(new Date(end.getTime() - rangeSecs * 1000)), end: fromDate(end) };
  }, [rangeSecs]);

  const caps = useAsync(() => signalsApi.getClientCapabilities({ serverId, range, filters, limit: 50 }), [serverId, range, filters]);
  const summary = useAsync(() => signalsApi.getFeedbackSummary({ serverId, range, limit: 50 }), [serverId, range]);
  const recent = useAsync(() => signalsApi.listFeedback({ serverId, range, rating, pageSize: 50 }), [serverId, range, rating]);

  const c = caps.data;
  const known = Number(c?.knownCalls ?? 0);
  const total = Number(c?.totalCalls ?? 0);
  const t = summary.data?.total;

  return (
    <div className="stack">
      <div className="row">
        <RangePicker value={rangeSecs} onChange={setRangeSecs} />
        <FilterChips filters={filters} onChange={setFilters} />
      </div>

      <div className="grid tiles">
        <StatTile label="Capabilities known" value={c ? (total ? pct(known / total) : "–") : "…"} foot={c ? `${num(known)} of ${num(total)} requests` : undefined} />
        <StatTile label="Elicitation" value={c ? share(c.rows, "elicitation", known) : "…"} foot="of requests with known capabilities" />
        <StatTile label="MCP Apps (UI)" value={c ? share(c.rows, "extensions.io.modelcontextprotocol/ui", known) : "…"} foot="of requests with known capabilities" />
        <StatTile label="Feedback" value={t ? num(t.feedback) : "…"} foot={t ? `${pct(t.feedbackRate)} of calls rated` : undefined} />
        <StatTile label="Positive" value={t ? (Number(t.feedback) ? pct(t.positiveShare) : "–") : "…"} foot={t ? `${num(t.negative)} negative` : undefined} />
      </div>

      <div className="grid cols-2">
        <Card title="Client capabilities" hint="share of requests whose client declared it" flush>
          <ErrorNotice error={caps.error} />
          <div className="table-wrap">
            <table className="barlist">
              <thead>
                <tr>
                  <th>Capability</th>
                  <th className="bar-cell" aria-hidden />
                  <th className="num">Share</th>
                  <th className="num">Requests</th>
                  <th>Clients</th>
                </tr>
              </thead>
              <tbody>
                {c?.rows.map((r) => (
                  <tr key={r.capability}>
                    <td className="key" title={r.capability}>{capabilityLabel(r.capability)}</td>
                    <td className="bar-cell"><div className="bar" style={{ width: `${r.share * 100}%` }} /></td>
                    <td className="num">{pct(r.share)}</td>
                    <td className="num">{num(r.calls)}</td>
                    <td className="small" title={`${num(r.clients)} distinct clients`}>{r.topClients.join(", ") || <span className="muted">unidentified</span>}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            {c && c.rows.length === 0 && (
              <div className="empty">
                {known ? "Clients declared no capabilities" : "No capability data: update the Sancho SDK in your server to record it"}
              </div>
            )}
          </div>
        </Card>

        <Card title="Feedback by tool" hint="from your server's feedback() calls" flush>
          <ErrorNotice error={summary.error} />
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Tool</th>
                  <th className="num">Calls</th>
                  <th className="num">Feedback</th>
                  <th className="num">Rated</th>
                  <th className="num">Positive</th>
                </tr>
              </thead>
              <tbody>
                {summary.data?.rows.map((r) => (
                  <tr key={r.target}>
                    <td>{r.target || <span className="muted" title="Feedback that names neither a tool nor a recorded call">(no tool)</span>}</td>
                    <td className="num">{num(r.calls)}</td>
                    <td className="num">{num(r.feedback)}</td>
                    <td className="num" title={`${num(r.ratedCalls)} calls with feedback`}>{Number(r.calls) ? pct(r.feedbackRate) : "–"}</td>
                    <td className="num" title={`${num(r.positive)} positive, ${num(r.negative)} negative`}>{pct(r.positiveShare)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            {summary.data && summary.data.rows.length === 0 && <div className="empty">No feedback in range. Report it with the SDK's feedback() call.</div>}
          </div>
        </Card>
      </div>

      <Card title="Recent feedback" flush>
        <div className="row" style={{ padding: "0 16px" }}>
          <select aria-label="Rating filter" value={rating} onChange={(e) => setRating(e.target.value)}>
            <option value="">Any rating</option>
            <option value="positive">Positive</option>
            <option value="negative">Negative</option>
          </select>
        </div>
        <ErrorNotice error={recent.error} />
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Time</th>
                <th>Rating</th>
                <th>Tool</th>
                <th>Reason</th>
                <th>Event</th>
              </tr>
            </thead>
            <tbody>
              {recent.data?.feedback.map((f) => (
                <tr key={f.feedbackId}>
                  <td className="mono">{dateTime(toDate(f.time))}</td>
                  <td><RatingBadge rating={f.rating} /></td>
                  <td>{f.target || <span className="muted">–</span>}</td>
                  <td>{f.reason || <span className="muted">–</span>}</td>
                  <td className="mono small">{f.eventId ? f.eventId.slice(0, 8) : <span className="muted" title="Not linked to a recorded call">–</span>}</td>
                </tr>
              ))}
            </tbody>
          </table>
          {recent.data && recent.data.feedback.length === 0 && <div className="empty">No feedback</div>}
        </div>
      </Card>
    </div>
  );
}

function share(rows: { capability: string; share: number }[], key: string, known: number): string {
  if (!known) return "–";
  return pct(rows.find((r) => r.capability === key)?.share ?? 0);
}
