import type { EventFeedback } from "./gen/sancho/monitor/v1/analytics_pb";
import { dateTime } from "./format";
import { toDate } from "./api";

/** Readable names of well-known client capability keys (ADR 0015); others show the raw key. */
const LABELS: Record<string, string> = {
  elicitation: "Elicitation",
  "elicitation.form": "Elicitation: forms",
  "elicitation.url": "Elicitation: URL mode",
  sampling: "Sampling",
  "sampling.tools": "Sampling with tools",
  "sampling.context": "Sampling with context",
  roots: "Roots",
  "roots.listChanged": "Roots: change notifications",
  tasks: "Tasks",
  extensions: "Any extension",
  "extensions.io.modelcontextprotocol/ui": "MCP Apps (UI)",
  "extensions.io.modelcontextprotocol/tasks": "Tasks extension",
  experimental: "Experimental features",
};

export function capabilityLabel(key: string): string {
  return LABELS[key] ?? key;
}

/** Capability keys of one event as chips. */
export function CapabilityList({ keys, known }: { keys: string[]; known: boolean }) {
  if (!known) return <span className="muted" title="The SDK could not see the client's capabilities for this request (for example stateless HTTP with a client older than MCP 2026-07-28)">unknown</span>;
  if (keys.length === 0) return <span className="muted">none declared</span>;
  return (
    <span className="row" style={{ gap: 4, flexWrap: "wrap" }}>
      {keys.map((k) => (
        <span key={k} className="badge neutral" title={k}>{capabilityLabel(k)}</span>
      ))}
    </span>
  );
}

export function RatingBadge({ rating }: { rating: string }) {
  return rating === "positive" ? <span className="badge good">positive</span> : <span className="badge critical">negative</span>;
}

/** Feedback reported on one event. */
export function EventFeedbackList({ items }: { items: EventFeedback[] }) {
  return (
    <span className="stack" style={{ gap: 4 }}>
      {items.map((f) => (
        <span key={f.feedbackId} className="row" style={{ gap: 8 }}>
          <RatingBadge rating={f.rating} />
          {f.reason && <span>{f.reason}</span>}
          <span className="muted small">{dateTime(toDate(f.time))}</span>
          {Object.keys(f.attributes).length > 0 && <code className="small">{JSON.stringify(f.attributes)}</code>}
        </span>
      ))}
    </span>
  );
}
