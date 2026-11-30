import { CallStatus, Transport } from "./gen/sancho/mcp/v1/mcp_pb";

const nf = new Intl.NumberFormat();
const compact = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });

export const num = (v: number | bigint) => nf.format(Number(v));
export const short = (v: number | bigint) => compact.format(Number(v));
export const pct = (v: number) => `${(v * 100).toFixed(v > 0 && v < 0.01 ? 2 : 1)}%`;

export function ms(v: number): string {
  if (!isFinite(v) || v <= 0) return "–";
  if (v >= 1000) return `${(v / 1000).toFixed(v >= 10000 ? 0 : 1)} s`;
  if (v >= 10) return `${v.toFixed(0)} ms`;
  return `${v.toFixed(1)} ms`;
}

export function bytes(v: number | bigint): string {
  const n = Number(v);
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 ** 3) return `${(n / 1024 / 1024).toFixed(1)} MB`;
  return `${(n / 1024 ** 3).toFixed(1)} GB`;
}

export function ago(d?: Date): string {
  if (!d) return "never";
  const s = Math.round((Date.now() - d.getTime()) / 1000);
  if (s < 5) return "just now";
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

export const dateTime = (d?: Date) =>
  d ? d.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "medium" }) : "–";
export const time = (d?: Date) => (d ? d.toLocaleTimeString() : "–");

export const statusLabel: Record<CallStatus, string> = {
  [CallStatus.UNSPECIFIED]: "unknown",
  [CallStatus.OK]: "ok",
  [CallStatus.TOOL_ERROR]: "tool error",
  [CallStatus.PROTOCOL_ERROR]: "protocol error",
  [CallStatus.INPUT_REQUIRED]: "input required",
  [CallStatus.CANCELLED]: "cancelled",
  [CallStatus.TIMEOUT]: "timeout",
};

/** Status tone for badges; always shown together with a text label. */
export function statusTone(s: CallStatus): "good" | "warning" | "critical" | "neutral" {
  switch (s) {
    case CallStatus.OK:
      return "good";
    case CallStatus.INPUT_REQUIRED:
    case CallStatus.CANCELLED:
      return "warning";
    case CallStatus.TOOL_ERROR:
    case CallStatus.PROTOCOL_ERROR:
    case CallStatus.TIMEOUT:
      return "critical";
    default:
      return "neutral";
  }
}

export const transportLabel: Record<Transport, string> = {
  [Transport.UNSPECIFIED]: "unknown",
  [Transport.STDIO]: "stdio",
  [Transport.STREAMABLE_HTTP]: "streamable-http",
  [Transport.SSE]: "sse",
  [Transport.OTHER]: "other",
};
