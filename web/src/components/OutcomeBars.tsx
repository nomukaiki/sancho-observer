import { useLayoutEffect, useRef, useState } from "react";

export interface OutcomeStack {
  time: Date;
  /** Counts in the order of `parts`. */
  values: number[];
}

export interface OutcomePart {
  key: string;
  label: string;
  color: string;
}

const PAD = { top: 8, right: 12, bottom: 22, left: 40 };

function niceMax(v: number): number {
  if (v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

/**
 * Stacked bars of session outcomes per time bucket. Legend above, per-bucket tooltip on
 * hover (the hit area is the full column), 2px surface gaps between segments.
 */
export function OutcomeBars({ data, parts, height = 200, title, legend = true }: { data: OutcomeStack[]; parts: OutcomePart[]; height?: number; title: string; /** Hide when the page already shows one. */ legend?: boolean }) {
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

  const n = data.length;
  const total = (d: OutcomeStack) => d.values.reduce((a, b) => a + b, 0);
  if (n === 0 || data.every((d) => total(d) === 0)) {
    return (
      <div className="chart" ref={ref}>
        <div className="empty">No sessions in this range</div>
      </div>
    );
  }
  const max = niceMax(Math.max(...data.map(total)));
  const iw = width - PAD.left - PAD.right;
  const ih = height - PAD.top - PAD.bottom;
  const slot = iw / n;
  const bw = Math.max(1, Math.min(24, slot - 2));
  const y = (v: number) => PAD.top + ih - (v / max) * ih;
  const span = n > 1 ? data[n - 1].time.getTime() - data[0].time.getTime() : 0;
  const label = (d: Date) =>
    span <= 2 * 86400_000 ? d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" }) : d.toLocaleDateString(undefined, { month: "short", day: "numeric" });
  const xTickCount = Math.max(2, Math.min(6, Math.floor(iw / 110)));
  const xTicks = n > 1 ? Array.from({ length: xTickCount }, (_, k) => Math.round((k / (xTickCount - 1)) * (n - 1))) : [0];

  return (
    <div className="chart" ref={ref}>
      {legend && (
        <div className="legend" aria-hidden>
          {parts.map((p) => (
            <span key={p.key}>
              <i style={{ background: p.color }} />
              {p.label}
            </span>
          ))}
        </div>
      )}
      <svg viewBox={`0 0 ${width} ${height}`} height={height} role="img" aria-label={title} onPointerLeave={() => setHover(null)}>
        {[0, 0.5, 1].map((f) => (
          <g key={f}>
            <line className="gridline" x1={PAD.left} x2={width - PAD.right} y1={y(f * max)} y2={y(f * max)} />
            <text className="axis-label" x={PAD.left - 8} y={y(f * max) + 4} textAnchor="end">
              {Math.round(f * max)}
            </text>
          </g>
        ))}
        {xTicks.map((i) => (
          <text key={i} className="axis-label" x={PAD.left + slot * (i + 0.5)} y={height - 4} textAnchor="middle">
            {label(data[i].time)}
          </text>
        ))}
        {data.map((d, i) => {
          const x = PAD.left + slot * i + (slot - bw) / 2;
          let acc = 0;
          const segs = d.values.map((v, k) => {
            if (v <= 0) return null;
            const top = y(acc + v);
            const bottom = y(acc);
            acc += v;
            const h = Math.max(1, bottom - top - (acc === v ? 0 : 2)); // 2px gap above the previous segment
            return <rect key={k} x={x} y={top} width={bw} height={h} rx={Math.min(2, bw / 4)} fill={parts[k].color} opacity={hover === null || hover === i ? 1 : 0.55} />;
          });
          return (
            <g key={i} onPointerEnter={() => setHover(i)}>
              {segs}
              <rect x={PAD.left + slot * i} y={PAD.top} width={slot} height={ih} fill="transparent" />
            </g>
          );
        })}
      </svg>
      {hover !== null && (
        <div
          className="tooltip"
          style={{
            top: 24,
            left: PAD.left + slot * hover > width * 0.6 ? undefined : PAD.left + slot * (hover + 1) + 8,
            right: PAD.left + slot * hover > width * 0.6 ? width - PAD.left - slot * hover + 8 : undefined,
          }}
        >
          <div className="t-head">{data[hover].time.toLocaleString()}</div>
          {parts.map((p, k) => (
            <div className="t-row" key={p.key}>
              <span>
                <i style={{ background: p.color }} />
                {p.label}
              </span>
              <b>{data[hover].values[k]}</b>
            </div>
          ))}
          <div className="t-row">
            <span>Sessions</span>
            <b>{total(data[hover])}</b>
          </div>
        </div>
      )}
    </div>
  );
}
