import type { Stats } from "../gen/sancho/monitor/v1/analytics_pb";
import { ms, num, pct } from "../format";

export interface BarRow {
  key: string;
  label?: string;
  stats?: Stats;
}

/** Ranked horizontal bars (calls) with error rate and p95 columns. Rows can be clicked to filter. */
export function BarList({ rows, onSelect, empty = "No data", keyLabel, noneLabel = "(none)", noneHint }: {
  rows: BarRow[];
  onSelect?: (key: string) => void;
  empty?: string;
  keyLabel: string;
  /** Shown for the row with an empty key. */
  noneLabel?: string;
  /** Tooltip explaining the empty-key row. */
  noneHint?: string;
}) {
  if (rows.length === 0) return <div className="empty">{empty}</div>;
  const max = Math.max(1, ...rows.map((r) => Number(r.stats?.calls ?? 0)));
  return (
    <div className="table-wrap">
      <table className="barlist">
        <thead>
          <tr>
            <th>{keyLabel}</th>
            <th className="bar-cell" aria-hidden />
            <th className="num">Calls</th>
            <th className="num">Errors</th>
            <th className="num">p95</th>
          </tr>
        </thead>
        <tbody>
          {rows.map((r) => {
            const calls = Number(r.stats?.calls ?? 0);
            return (
              <tr
                key={r.key}
                className={onSelect ? "clickable" : undefined}
                onClick={onSelect ? () => onSelect(r.key) : undefined}
                title={onSelect ? `Filter by ${r.label ?? r.key}` : undefined}
              >
                <td className="key">{r.label ?? (r.key || <span className="muted" title={noneHint}>{noneLabel}</span>)}</td>
                <td className="bar-cell">
                  <div className="bar" style={{ width: `${(calls / max) * 100}%` }} />
                </td>
                <td className="num">{num(calls)}</td>
                <td className="num">{calls ? pct(r.stats?.errorRate ?? 0) : "–"}</td>
                <td className="num">{ms(r.stats?.p95Ms ?? 0)}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
