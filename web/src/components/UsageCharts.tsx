import { useLayoutEffect, useRef, useState } from "react";

/** Storage meter: used against a limit, with the share past 80% and 100% marked by tone and text. */
export function Meter({ used, limit, label }: { used: number; limit: number; label: string }) {
  const f = limit > 0 ? used / limit : 0;
  const tone = f >= 1 ? "critical" : f >= 0.8 ? "warning" : "good";
  return (
    <div className="meter" role="meter" aria-valuemin={0} aria-valuemax={limit} aria-valuenow={used} aria-label={label}>
      <div className={`meter-fill ${tone}`} style={{ width: `${Math.min(100, f * 100)}%` }} />
    </div>
  );
}

export interface Part {
  key: string;
  label: string;
  value: number;
  color: string;
}

/** One horizontal bar split into parts (e.g. payloads and metadata), with a legend below. */
export function PartsBar({ parts, format }: { parts: Part[]; format: (v: number) => string }) {
  const total = parts.reduce((a, p) => a + p.value, 0);
  if (total <= 0) return <div className="empty">Nothing stored yet</div>;
  return (
    <div>
      <div className="parts-bar" role="img" aria-label={parts.map((p) => `${p.label} ${format(p.value)}`).join(", ")}>
        {parts.map((p) => (p.value > 0 ? <span key={p.key} style={{ width: `${(p.value / total) * 100}%`, background: p.color }} /> : null))}
      </div>
      <div className="legend" style={{ marginTop: 8 }}>
        {parts.map((p) => (
          <span key={p.key}>
            <i style={{ background: p.color }} />
            {p.label} <b>{format(p.value)}</b> <span className="muted">({Math.round((p.value / total) * 100)}%)</span>
          </span>
        ))}
      </div>
    </div>
  );
}

export interface Column {
  label: string;
  /** Stacked values, bottom first. */
  values: number[];
}

const PAD = { top: 8, right: 8, bottom: 22, left: 48 };

function niceMax(v: number): number {
  if (v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

/** Stacked columns per day (or week), hand-drawn SVG with a hover tooltip. */
export function Columns({
  columns,
  series,
  format,
  title,
  height = 200,
}: {
  columns: Column[];
  series: { label: string; color: string }[];
  format: (v: number) => string;
  title: string;
  height?: number;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(600);
  const [hover, setHover] = useState<number | null>(null);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const ro = new ResizeObserver(([e]) => e.contentRect.width > 0 && setWidth(Math.max(240, e.contentRect.width)));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  const n = columns.length;
  const max = niceMax(Math.max(0, ...columns.map((c) => c.values.reduce((a, b) => a + b, 0))));
  const iw = width - PAD.left - PAD.right;
  const ih = height - PAD.top - PAD.bottom;
  const slot = n > 0 ? iw / n : iw;
  const bw = Math.max(2, Math.min(28, slot * 0.7));
  const y = (v: number) => PAD.top + ih - (v / max) * ih;
  const ticks = [0, 0.5, 1].map((f) => f * max);
  const every = Math.max(1, Math.ceil(n / Math.max(2, Math.floor(iw / 80))));
  if (n === 0)
    return (
      <div className="chart" ref={ref}>
        <div className="empty">No data yet</div>
      </div>
    );
  return (
    <div className="chart" ref={ref}>
      {series.length > 1 && (
        <div className="legend" aria-hidden>
          {series.map((s) => (
            <span key={s.label}>
              <i style={{ background: s.color }} />
              {s.label}
            </span>
          ))}
        </div>
      )}
      <svg viewBox={`0 0 ${width} ${height}`} height={height} role="img" aria-label={title} onPointerLeave={() => setHover(null)}>
        {ticks.map((v) => (
          <g key={v}>
            <line className="gridline" x1={PAD.left} x2={width - PAD.right} y1={y(v)} y2={y(v)} />
            <text className="axis-label" x={PAD.left - 8} y={y(v) + 4} textAnchor="end">
              {v === 0 ? "0" : format(v)}
            </text>
          </g>
        ))}
        {columns.map((c, i) => {
          const x = PAD.left + i * slot + (slot - bw) / 2;
          let acc = 0;
          return (
            <g key={c.label} onPointerEnter={() => setHover(i)}>
              <rect x={PAD.left + i * slot} y={PAD.top} width={slot} height={ih} fill="transparent" />
              {c.values.map((v, k) => {
                if (v <= 0) return null;
                const top = y(acc + v);
                const h = y(acc) - top;
                acc += v;
                return <rect key={k} x={x} y={top} width={bw} height={Math.max(1, h)} rx={2} fill={series[k]?.color} opacity={hover === null || hover === i ? 1 : 0.55} />;
              })}
              {i % every === 0 && (
                <text className="axis-label" x={x + bw / 2} y={height - 4} textAnchor="middle">
                  {c.label}
                </text>
              )}
            </g>
          );
        })}
      </svg>
      {hover !== null && columns[hover] && (
        <div className="tooltip" style={{ left: Math.min(width - 160, PAD.left + hover * slot + slot / 2 + 8), top: 8 }}>
          <div className="t-head">{columns[hover].label}</div>
          {series.map((s, k) => (
            <div className="t-row" key={s.label}>
              <span>
                <i style={{ background: s.color }} />
                {s.label}
              </span>
              <b>{format(columns[hover].values[k] ?? 0)}</b>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

/** Ranked rows with a bar for their share, the value and a second figure. */
export function ShareList({
  rows,
  format,
  second,
  empty = "Nothing yet",
}: {
  rows: { key: string; label: string; value: number; extra?: number }[];
  format: (v: number) => string;
  second?: (v: number) => string;
  empty?: string;
}) {
  if (rows.length === 0) return <div className="empty">{empty}</div>;
  const max = Math.max(1, ...rows.map((r) => r.value));
  return (
    <div className="table-wrap">
      <table className="barlist">
        <tbody>
          {rows.map((r) => (
            <tr key={r.key}>
              <td className="key">{r.label}</td>
              <td className="bar-cell">
                <div className="bar" style={{ width: `${(r.value / max) * 100}%` }} />
              </td>
              <td className="num">{format(r.value)}</td>
              {second && <td className="num muted">{second(r.extra ?? 0)}</td>}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
