import { Dimension, type Filter } from "./gen/sancho/monitor/v1/analytics_pb";

export type FilterInit = Pick<Filter, "dimension" | "values">;

export const dimensionLabel: Record<Dimension, string> = {
  [Dimension.UNSPECIFIED]: "",
  [Dimension.METHOD]: "Method",
  [Dimension.TARGET]: "Tool / target",
  [Dimension.STATUS]: "Status",
  [Dimension.CLIENT_NAME]: "Client",
  [Dimension.CLIENT_VERSION]: "Client version",
  [Dimension.PROTOCOL_VERSION]: "Protocol",
  [Dimension.TRANSPORT]: "Transport",
  [Dimension.SERVER_VERSION]: "Server version",
  [Dimension.USER]: "User",
  [Dimension.ACCOUNT]: "Account",
};

export function withFilter(filters: FilterInit[], dimension: Dimension, value: string): FilterInit[] {
  const rest = filters.filter((f) => f.dimension !== dimension);
  return [...rest, { dimension, values: [value] }];
}

export function FilterChips({ filters, onChange }: { filters: FilterInit[]; onChange: (f: FilterInit[]) => void }) {
  if (filters.length === 0) return null;
  return (
    <div className="row">
      {filters.map((f) => (
        <span className="chip" key={f.dimension}>
          {dimensionLabel[f.dimension]}: <b>{f.values.join(", ") || "(none)"}</b>
          <button aria-label="Remove filter" onClick={() => onChange(filters.filter((x) => x !== f))}>
            ×
          </button>
        </span>
      ))}
      <button className="link small" onClick={() => onChange([])}>
        Clear all
      </button>
    </div>
  );
}

export const RANGES = [
  ["1h", 3600],
  ["24h", 86400],
  ["7d", 7 * 86400],
  ["30d", 30 * 86400],
] as const;

export function RangePicker({ value, onChange }: { value: number; onChange: (s: number) => void }) {
  return (
    <div className="segmented" role="group" aria-label="Time range">
      {RANGES.map(([label, secs]) => (
        <button key={label} className={value === secs ? "on" : undefined} onClick={() => onChange(secs)}>
          {label}
        </button>
      ))}
    </div>
  );
}
