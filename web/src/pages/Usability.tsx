import { useMemo, useState } from "react";
import { analyticsApi, fromDate, toDate } from "../api";
import { useAsync } from "../useAsync";
import type { ToolChange, ToolUsability, UsabilityFlag } from "../gen/sancho/monitor/v1/analytics_pb";
import { Card, ErrorNotice, StatTile } from "../components/ui";
import { RangePicker } from "../filters";
import { dateTime, num, pct, short } from "../format";

// Tool usability (ADR 0013): how well agents understand each tool.

const flagLabel: Record<string, string> = {
  invalid_params: "invalid params",
  retries: "retries",
  wrong_tool_hops: "switches tool",
  input_required: "input required",
  large_results: "large results",
};

const flagHint: Record<string, string> = {
  invalid_params: "≥ 5% of calls rejected with JSON-RPC -32602 (critical from 20%): agents misread the input schema or description",
  retries: "after ≥ 50% of failures the agent calls the same tool again shortly: it is guessing",
  wrong_tool_hops: "after ≥ 30% of failures the agent switches to another tool: it may have picked the wrong one",
  input_required: "≥ 20% of calls end with input_required",
  large_results: "p95 result ≥ 10k tokens (critical from 25k, a common host limit): costs agents context",
};

const tone = (s: string) => (s === "critical" ? "critical" : s === "warning" ? "warning" : "neutral");

function Flags({ flags }: { flags: UsabilityFlag[] }) {
  if (flags.length === 0) return <span className="badge good">ok</span>;
  return (
    <span className="row" style={{ gap: 4 }}>
      {flags.map((f) => (
        <span key={f.kind} className={`badge ${tone(f.severity)}`} title={`${f.severity}: ${flagHint[f.kind] ?? ""}`}>
          {flagLabel[f.kind] ?? f.kind}
        </span>
      ))}
    </span>
  );
}

/** A rate with its count, or "–" when there is nothing to divide by. */
function Rate({ rate, count, of }: { rate: number; count: bigint; of: bigint }) {
  if (Number(of) === 0) return <span className="muted">–</span>;
  return (
    <span title={`${num(count)} of ${num(of)}`}>
      {pct(rate)} <span className="muted small">({num(count)})</span>
    </span>
  );
}

const tokens = (v: number) => (v > 0 ? `≈${short(Math.round(v))}` : "–");

export function Usability({ serverId }: { serverId: string }) {
  const [rangeSecs, setRangeSecs] = useState(7 * 86400);
  const [tick, setTick] = useState(0);
  const range = useMemo(() => {
    const end = new Date();
    return { start: fromDate(new Date(end.getTime() - rangeSecs * 1000)), end: fromDate(end) };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [rangeSecs, tick]);
  const res = useAsync(() => analyticsApi.getToolUsability({ serverId, range, limit: 100 }), [serverId, range]);
  const d = res.data;
  const t = d?.total;
  const follow = d?.followUpSeconds ?? 60;

  return (
    <div className="stack">
      <div className="row">
        <RangePicker value={rangeSecs} onChange={setRangeSecs} />
        <button onClick={() => setTick((x) => x + 1)}>Refresh</button>
        <span className="muted small">
          How well agents understand your tools: tool calls only, sessions grouped by session key, else trace id.
        </span>
      </div>
      <ErrorNotice error={res.error} />

      <div className="grid tiles">
        <StatTile label="Tool calls" value={t ? short(t.calls) : "…"} foot={t ? `${num(t.errors)} failed` : undefined} />
        <StatTile
          label="Invalid params"
          value={t ? (t.calls ? pct(t.invalidParamsRate) : "–") : "…"}
          foot={t ? `${num(t.invalidParams)} calls with -32602` : undefined}
        />
        <StatTile
          label="Retry after error"
          value={t ? (t.failedInSessions ? pct(t.retryRate) : "–") : "…"}
          foot={t ? `same tool within ${follow}s · ${num(t.retriesRecovered)} recovered` : undefined}
        />
        <StatTile
          label="Switch after error"
          value={t ? (t.failedInSessions ? pct(t.hopRate) : "–") : "…"}
          foot={`other tool within ${follow}s`}
        />
        <StatTile label="Input required" value={t ? (t.calls ? pct(t.inputRequiredRate) : "–") : "…"} foot="of tool calls" />
        <StatTile label="Result size p95" value={t ? tokens(t.responseTokensP95) : "…"} foot="tokens (bytes ÷ 4), successful calls" />
      </div>

      <Card title="Tools" hint="hover a flag for its threshold" flush>
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Tool</th>
                <th className="num">Calls</th>
                <th className="num">Invalid params</th>
                <th className="num" title={`Failed calls followed by the same tool within ${follow}s, of failed calls in sessions`}>
                  Retry after error
                </th>
                <th className="num" title={`Failed calls followed by another tool within ${follow}s, of failed calls in sessions`}>
                  Switch after error
                </th>
                <th className="num">Input required</th>
                <th className="num" title="Approximate tokens of successful results (response bytes ÷ 4)">Result p50 / p95</th>
                <th>Flags</th>
              </tr>
            </thead>
            <tbody>
              {d?.tools.map((u: ToolUsability) => (
                <tr key={u.tool}>
                  <td>{u.tool}</td>
                  <td className="num">{num(u.calls)}</td>
                  <td className="num"><Rate rate={u.invalidParamsRate} count={u.invalidParams} of={u.calls} /></td>
                  <td className="num"><Rate rate={u.retryRate} count={u.retries} of={u.failedInSessions} /></td>
                  <td className="num"><Rate rate={u.hopRate} count={u.hops} of={u.failedInSessions} /></td>
                  <td className="num"><Rate rate={u.inputRequiredRate} count={u.inputRequired} of={u.calls} /></td>
                  <td className="num">
                    {tokens(u.responseTokensP50)} / {tokens(u.responseTokensP95)}
                  </td>
                  <td><Flags flags={u.flags} /></td>
                </tr>
              ))}
            </tbody>
          </table>
          {d && d.tools.length === 0 && <div className="empty">No tool calls in range</div>}
        </div>
      </Card>

      <div className="grid cols-2">
        <Card title="Description & schema changes" hint="from catalog snapshots · newest first">
          {d && d.changes.length === 0 && <div className="empty">No tool definition changed in range</div>}
          <div className="stack">
            {d?.changes.map((c, i) => <ChangeItem key={`${c.tool}-${c.catalogHash}-${i}`} c={c} />)}
          </div>
        </Card>
        <Card title="After a failure, agents call…" hint={`another tool within ${follow}s, same session`} flush>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Failed tool</th>
                  <th>Next call</th>
                  <th className="num">Times</th>
                </tr>
              </thead>
              <tbody>
                {d?.hops.slice(0, 15).map((h) => (
                  <tr key={`${h.from}->${h.to}`}>
                    <td>{h.from}</td>
                    <td>{h.to}</td>
                    <td className="num">{num(h.count)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
            {d && d.hops.length === 0 && <div className="empty">No tool switches after failures</div>}
          </div>
        </Card>
      </div>
    </div>
  );
}

function ChangeItem({ c }: { c: ToolChange }) {
  const b = c.before;
  const a = c.after;
  const row = (label: string, f: (u: ToolUsability) => string) =>
    b && a ? (
      <tr>
        <td className="muted">{label}</td>
        <td className="num">{f(b)}</td>
        <td className="num">{f(a)}</td>
      </tr>
    ) : null;
  return (
    <div>
      <div className="row" style={{ gap: 6 }}>
        <b>{c.tool}</b>
        {c.changed.map((k) => (
          <span key={k} className={`badge ${k === "removed" ? "warning" : "neutral"}`}>
            {k.replace("_", " ")}
          </span>
        ))}
        <span className="muted small">{dateTime(toDate(c.time))}</span>
      </div>
      {c.changed.includes("description") && (
        <details>
          <summary className="small">Description before / after</summary>
          <p className="small muted" style={{ whiteSpace: "pre-wrap" }}>
            <b>Before:</b> {c.descriptionBefore || "(empty)"}
          </p>
          <p className="small" style={{ whiteSpace: "pre-wrap" }}>
            <b>After:</b> {c.descriptionAfter || "(empty)"}
          </p>
        </details>
      )}
      {c.changed.includes("input_schema") && (
        <details>
          <summary className="small">Input schema before / after</summary>
          <pre className="small muted">{c.inputSchemaBefore || "(none)"}</pre>
          <pre className="small">{c.inputSchemaAfter || "(none)"}</pre>
        </details>
      )}
      {b && a ? (
        <table className="small">
          <thead>
            <tr>
              <th />
              <th className="num" title={`${dateTime(toDate(c.beforeRange?.start))} – ${dateTime(toDate(c.beforeRange?.end))}`}>Before</th>
              <th className="num" title={`${dateTime(toDate(c.afterRange?.start))} – ${dateTime(toDate(c.afterRange?.end))}`}>After</th>
            </tr>
          </thead>
          <tbody>
            {row("Calls", (u) => num(u.calls))}
            {row("Invalid params", (u) => (u.calls ? pct(u.invalidParamsRate) : "–"))}
            {row("Retry after error", (u) => (u.failedInSessions ? pct(u.retryRate) : "–"))}
            {row("Switch after error", (u) => (u.failedInSessions ? pct(u.hopRate) : "–"))}
            {row("Result p95", (u) => tokens(u.responseTokensP95))}
          </tbody>
        </table>
      ) : (
        <div className="muted small">Too recent or too old to compare.</div>
      )}
    </div>
  );
}
