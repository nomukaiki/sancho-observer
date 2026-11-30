import { useLayoutEffect, useMemo, useRef, useState } from "react";

export interface Series {
  key: string;
  label: string;
  /** CSS color, normally var(--series-N) assigned by entity, not rank. */
  color: string;
  /** null = no data in that bucket (drawn as a gap, not as zero). */
  values: (number | null)[];
}

interface Props {
  times: Date[];
  series: Series[];
  height?: number;
  format: (v: number) => string;
  /** Accessible summary for screen readers. */
  title: string;
}

const PAD = { top: 8, right: 12, bottom: 22, left: 48 };

function niceMax(v: number): number {
  if (v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

function timeLabel(d: Date, spanMs: number): string {
  if (spanMs <= 2 * 86400_000) return d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
  return d.toLocaleDateString(undefined, { month: "short", day: "numeric" });
}

/** Multi-series line chart: one y-axis, 2px lines, crosshair + tooltip on hover. */
export function LineChart({ times, series, height = 220, format, title }: Props) {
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

  const n = times.length;
  const max = useMemo(() => niceMax(Math.max(0, ...series.flatMap((s) => s.values.map((v) => v ?? 0)))), [series]);
  const iw = width - PAD.left - PAD.right;
  const ih = height - PAD.top - PAD.bottom;
  const x = (i: number) => PAD.left + (n <= 1 ? iw / 2 : (i / (n - 1)) * iw);
  const y = (v: number) => PAD.top + ih - (v / max) * ih;
  const span = n > 1 ? times[n - 1].getTime() - times[0].getTime() : 0;
  const yTicks = [0, 0.25, 0.5, 0.75, 1].map((f) => f * max);
  const xTickCount = Math.max(2, Math.min(6, Math.floor(iw / 110)));
  const xTicks = n > 1 ? Array.from({ length: xTickCount }, (_, k) => Math.round((k / (xTickCount - 1)) * (n - 1))) : [];

  const onMove = (e: React.PointerEvent<SVGSVGElement>) => {
    if (n === 0) return;
    const rect = e.currentTarget.getBoundingClientRect();
    const px = ((e.clientX - rect.left) / rect.width) * width;
    const i = Math.round(((px - PAD.left) / iw) * (n - 1));
    setHover(Math.min(n - 1, Math.max(0, i)));
  };

  // The wrapper (and its ref) is always rendered so the size observer attaches even when
  // the first render has no data.
  if (n === 0 || series.length === 0) {
    return (
      <div className="chart" ref={ref}>
        <div className="empty">No data in this range</div>
      </div>
    );
  }

  return (
    <div className="chart" ref={ref}>
      {series.length >= 2 && (
        <div className="legend" aria-hidden>
          {series.map((s) => (
            <span key={s.key}>
              <i style={{ background: s.color }} />
              {s.label}
            </span>
          ))}
        </div>
      )}
      <svg
        viewBox={`0 0 ${width} ${height}`}
        height={height}
        role="img"
        aria-label={title}
        onPointerMove={onMove}
        onPointerLeave={() => setHover(null)}
      >
        {yTicks.map((v) => (
          <g key={v}>
            <line className="gridline" x1={PAD.left} x2={width - PAD.right} y1={y(v)} y2={y(v)} />
            <text className="axis-label" x={PAD.left - 8} y={y(v) + 4} textAnchor="end">
              {v === 0 ? "0" : format(v)}
            </text>
          </g>
        ))}
        {xTicks.map((i) => (
          <text key={i} className="axis-label" x={x(i)} y={height - 4} textAnchor="middle">
            {timeLabel(times[i], span)}
          </text>
        ))}
        {series.map((s) => (
          <path
            key={s.key}
            className="series-line"
            stroke={s.color}
            d={linePath(s.values, x, y)}
          />
        ))}
        {hover !== null && (
          <g>
            <line className="crosshair" x1={x(hover)} x2={x(hover)} y1={PAD.top} y2={PAD.top + ih} />
            {series.map((s) =>
              s.values[hover] == null ? null : (
                <circle key={s.key} className="dot" cx={x(hover)} cy={y(s.values[hover]!)} r={4} fill={s.color} />
              ),
            )}
          </g>
        )}
        {/* Full-height hit area so the hover target is larger than the marks. */}
        <rect x={PAD.left} y={PAD.top} width={iw} height={ih} fill="transparent" />
      </svg>
      {hover !== null && (
        <div
          className="tooltip"
          style={{
            top: 24,
            left: x(hover) > width * 0.6 ? undefined : x(hover) + 12,
            right: x(hover) > width * 0.6 ? width - x(hover) + 12 : undefined,
          }}
        >
          <div className="t-head">{times[hover].toLocaleString()}</div>
          {series.map((s) => (
            <div className="t-row" key={s.key}>
              <span>
                <i style={{ background: s.color }} />
                {s.label}
              </span>
              <b>{s.values[hover] == null ? "no data" : format(s.values[hover]!)}</b>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

/** SVG path that breaks at null values. A lone point between gaps is drawn as a dot-sized segment. */
function linePath(values: (number | null)[], x: (i: number) => number, y: (v: number) => number): string {
  let d = "";
  let pen = false;
  values.forEach((v, i) => {
    if (v == null) {
      pen = false;
      return;
    }
    const px = x(i).toFixed(1);
    const py = y(v).toFixed(1);
    if (!pen) {
      const next = values[i + 1];
      d += `M${px},${py}` + (next == null ? `h0.01` : "");
      pen = true;
    } else {
      d += `L${px},${py}`;
    }
  });
  return d;
}
