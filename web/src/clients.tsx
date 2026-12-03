// Labels for requests whose MCP client is not known (ADR 0011).

/** Label for requests that did not identify their client. */
export const UNIDENTIFIED = "unidentified";

/** Why a request has no client. */
export const UNIDENTIFIED_HINT =
  "The request did not identify its client (no clientInfo in it or in its session) and its User-Agent did not name one.";

/** Tooltip for a client the collector inferred from the request's User-Agent. */
export const INFERRED_HINT =
  "Inferred from the User-Agent: the request itself did not identify its client.";

/** An event's client name, marked when it was inferred and explained when it is missing. */
export function ClientName({ name, inferred }: { name?: string; inferred?: boolean }) {
  if (!name) {
    return <span className="muted" title={UNIDENTIFIED_HINT}>{UNIDENTIFIED}</span>;
  }
  return (
    <span title={inferred ? INFERRED_HINT : undefined}>
      {name}
      {inferred && <span className="muted small"> (inferred)</span>}
    </span>
  );
}
