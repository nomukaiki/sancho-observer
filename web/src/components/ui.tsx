import type { ReactNode } from "react";
import { CallStatus } from "../gen/sancho/mcp/v1/mcp_pb";
import { statusLabel, statusTone } from "../format";
import { errorMessage } from "../api";

export function StatTile({ label, value, foot }: { label: string; value: ReactNode; foot?: ReactNode }) {
  return (
    <div className="card tile">
      <div className="label">{label}</div>
      <div className="value">{value}</div>
      {foot && <div className="foot">{foot}</div>}
    </div>
  );
}

export function StatusBadge({ status }: { status: CallStatus }) {
  return <span className={`badge ${statusTone(status)}`}>{statusLabel[status]}</span>;
}

export function ErrorNotice({ error }: { error: unknown }) {
  if (!error) return null;
  return <div className="notice error">{errorMessage(error)}</div>;
}

export function Card({ title, hint, children, flush }: { title?: string; hint?: ReactNode; children: ReactNode; flush?: boolean }) {
  return (
    <section className={`card${flush ? " flush" : ""}`}>
      {title && (
        <div className="card-head" style={flush ? { padding: "16px 16px 0" } : undefined}>
          <h2>{title}</h2>
          {hint && <span className="hint">{hint}</span>}
        </div>
      )}
      {children}
    </section>
  );
}

export function CopyButton({ text, label = "Copy", className }: { text: string; label?: string; className?: string }) {
  return (
    <button
      type="button"
      className={className}
      onClick={(e) => {
        const btn = e.currentTarget;
        navigator.clipboard?.writeText(text).then(
          () => {
            btn.textContent = "Copied";
            setTimeout(() => (btn.textContent = label), 1500);
          },
          () => undefined,
        );
      }}
    >
      {label}
    </button>
  );
}
