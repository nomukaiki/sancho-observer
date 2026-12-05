import type { CSSProperties, ReactNode } from "react";
import { pct } from "../format";

/**
 * A cell of the Overview board: spans differ per screen width so the board fills a 1280px
 * laptop, a 1920px monitor and a 2560px+ display without leaving empty margins.
 * xl ≥ 2200px, l ≥ 1400px, m ≥ 900px; below that every cell is full width.
 */
export function Cell({ xl, l, m = 12, children, className }: { xl: number; l: number; m?: number; children: ReactNode; className?: string }) {
  const style = { "--xl": xl, "--l": l, "--m": m } as CSSProperties;
  return (
    <div className={`cell${className ? ` ${className}` : ""}`} style={style}>
      {children}
    </div>
  );
}

/** Panel with a title, an optional question it answers and a right-hand slot. */
export function Panel({ title, question, right, children, flush, className }: {
  title: string;
  question?: string;
  right?: ReactNode;
  children: ReactNode;
  flush?: boolean;
  className?: string;
}) {
  return (
    <section className={`card panel${flush ? " flush" : ""}${className ? ` ${className}` : ""}`}>
      <header className="panel-head">
        <div>
          <h2>{title}</h2>
          {question && <div className="question">{question}</div>}
        </div>
        {right && <div className="panel-right">{right}</div>}
      </header>
      <div className="panel-body">{children}</div>
    </section>
  );
}

/**
 * Change against the previous period. `goodWhen` says which direction is good, so a drop in
 * errors reads as good and a drop in traffic as neutral. Always shows the number, never color
 * alone.
 */
export function Delta({ cur, prev, goodWhen = "neutral", mode = "relative", format }: {
  cur: number;
  prev: number;
  goodWhen?: "up" | "down" | "neutral";
  /** relative: +12%; points: +1.2 pp (for rates). */
  mode?: "relative" | "points";
  format?: (v: number) => string;
}) {
  if (!isFinite(cur) || !isFinite(prev)) return null;
  let text: string;
  let dir: number;
  if (mode === "points") {
    const d = cur - prev;
    dir = Math.abs(d) < 0.0005 ? 0 : Math.sign(d);
    text = dir === 0 ? "±0" : `${d > 0 ? "+" : "−"}${format ? format(Math.abs(d)) : (Math.abs(d) * 100).toFixed(1) + " pp"}`;
  } else {
    if (!prev) {
      if (!cur) return <span className="delta flat">±0</span>;
      return <span className="delta flat" title="nothing in the previous period">new</span>;
    }
    const r = (cur - prev) / prev;
    dir = Math.abs(r) < 0.005 ? 0 : Math.sign(r);
    text = dir === 0 ? "±0%" : `${r > 0 ? "+" : "−"}${Math.abs(r) >= 10 ? Math.round(Math.abs(r)) + "×" : pct(Math.abs(r)).replace(".0%", "%")}`;
  }
  // Small moves (under 5%, or under 0.5 pp for rates) are shown but not colored as news.
  const small = mode === "points" ? Math.abs(cur - prev) < 0.005 : Math.abs(cur - prev) < 0.05 * Math.abs(prev);
  const tone = dir === 0 || small || goodWhen === "neutral" ? "flat" : (dir > 0) === (goodWhen === "up") ? "better" : "worse";
  return (
    <span className={`delta ${tone}`} title="vs previous period">
      {dir > 0 ? "▲" : dir < 0 ? "▼" : ""} {text}
    </span>
  );
}

/** Tiny line for a KPI tile; nulls are gaps. */
export function Sparkline({ values, prev, color = "var(--series-1)", height = 36 }: { values: (number | null)[]; prev?: (number | null)[]; color?: string; height?: number }) {
  const w = 160;
  const all = [...values, ...(prev ?? [])].filter((v): v is number => v != null);
  if (values.length < 2 || all.length === 0) return <div className="spark" style={{ height }} />;
  const max = Math.max(...all) || 1;
  const x = (i: number) => (i / (values.length - 1)) * w;
  const y = (v: number) => height - 2 - (v / max) * (height - 4);
  const path = (vs: (number | null)[]) => {
    let d = "";
    let pen = false;
    vs.forEach((v, i) => {
      if (v == null) return void (pen = false);
      d += `${pen ? "L" : "M"}${x(i).toFixed(1)},${y(v).toFixed(1)}`;
      pen = true;
    });
    return d;
  };
  const line = path(values);
  const firstIdx = values.findIndex((v) => v != null);
  let lastIdx = -1;
  values.forEach((v, i) => v != null && (lastIdx = i));
  return (
    <svg className="spark" viewBox={`0 0 ${w} ${height}`} preserveAspectRatio="none" height={height} aria-hidden>
      {firstIdx >= 0 && <path d={`${line}L${x(lastIdx)},${height}L${x(firstIdx)},${height}Z`} fill={color} opacity={0.12} />}
      {prev && <path d={path(prev)} fill="none" stroke="var(--text-muted)" strokeWidth={1} strokeDasharray="3 3" vectorEffect="non-scaling-stroke" opacity={0.7} />}
      <path d={line} fill="none" stroke={color} strokeWidth={1.75} vectorEffect="non-scaling-stroke" strokeLinejoin="round" />
    </svg>
  );
}

/** KPI tile: value, change vs previous period, a footnote and a sparkline of the range. */
export function Kpi({ label, value, delta, foot, spark, tone }: {
  label: string;
  value: ReactNode;
  delta?: ReactNode;
  foot?: ReactNode;
  spark?: ReactNode;
  tone?: "good" | "warning" | "critical";
}) {
  return (
    <div className={`card kpi${tone ? ` tone-${tone}` : ""}`}>
      <div className="kpi-top">
        <span className="label">{label}</span>
        {delta}
      </div>
      <div className="value">{value}</div>
      {foot && <div className="foot">{foot}</div>}
      {spark}
    </div>
  );
}

/** Thin proportional bar of parts (e.g. statuses or session outcomes) with a legend. */
export function PartsBar({ parts }: { parts: { key: string; label: string; value: number; color: string }[] }) {
  const total = parts.reduce((a, p) => a + p.value, 0);
  if (!total) return null;
  return (
    <div>
      <div className="parts-bar" role="img" aria-label={parts.map((p) => `${p.label} ${p.value}`).join(", ")}>
        {parts.map((p) =>
          p.value ? <span key={p.key} style={{ flexGrow: p.value, background: p.color }} title={`${p.label}: ${p.value}`} /> : null,
        )}
      </div>
      <div className="legend parts-legend">
        {parts.map((p) => (
          <span key={p.key}>
            <i style={{ background: p.color }} />
            {p.label} <b>{pct(p.value / total)}</b>
          </span>
        ))}
      </div>
    </div>
  );
}
