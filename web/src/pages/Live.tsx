import { useEffect, useRef, useState } from "react";
import { liveApi, toDate, errorMessage } from "../api";
import type { Event } from "../gen/sancho/monitor/v1/analytics_pb";
import type { LiveTick } from "../gen/sancho/monitor/v1/live_pb";
import { Card, StatTile, StatusBadge } from "../components/ui";
import { ms, time } from "../format";
import { ClientName } from "../clients";

const MAX_ROWS = 200;

export function Live({ serverId, onEvent }: { serverId: string; onEvent?: (newest: Date) => void }) {
  const [events, setEvents] = useState<{ ev: Event; fresh: boolean }[]>([]);
  const [tick, setTick] = useState<LiveTick>();
  const [state, setState] = useState<"connecting" | "live" | "error">("connecting");
  const [error, setError] = useState("");
  const [paused, setPaused] = useState(false);
  const onEventRef = useRef(onEvent);
  onEventRef.current = onEvent;

  useEffect(() => {
    if (paused) return;
    const ctrl = new AbortController();
    let retry: ReturnType<typeof setTimeout> | undefined;
    const run = async () => {
      setState("connecting");
      try {
        for await (const msg of liveApi.streamEvents({ serverId, tickSeconds: 3 }, { signal: ctrl.signal })) {
          setState("live");
          if (msg.message.case === "tick") setTick(msg.message.value);
          if (msg.message.case === "events") {
            const incoming = [...msg.message.value.events].reverse().map((ev) => ({ ev, fresh: true }));
            const newest = incoming
              .map(({ ev }) => toDate(ev.time))
              .reduce<Date | undefined>((a, d) => (d && (!a || d > a) ? d : a), undefined);
            if (newest) onEventRef.current?.(newest);
            setEvents((prev) => [...incoming, ...prev.map((p) => ({ ...p, fresh: false }))].slice(0, MAX_ROWS));
          }
        }
      } catch (err) {
        if (ctrl.signal.aborted) return;
        setState("error");
        setError(errorMessage(err));
      }
      if (!ctrl.signal.aborted) retry = setTimeout(run, 3000); // reconnect
    };
    run();
    return () => {
      ctrl.abort();
      clearTimeout(retry);
    };
  }, [serverId, paused]);

  return (
    <div className="stack">
      <div className="row">
        {paused ? (
          <span className="badge neutral">paused</span>
        ) : state === "live" ? (
          <span className="row small"><span className="live-dot" /> streaming</span>
        ) : state === "error" ? (
          <span className="badge critical">disconnected: {error} · retrying</span>
        ) : (
          <span className="muted small">connecting…</span>
        )}
        <button onClick={() => setPaused((p) => !p)}>{paused ? "Resume" : "Pause"}</button>
        <button onClick={() => setEvents([])}>Clear</button>
      </div>
      <div className="grid tiles">
        <StatTile label="Requests / s" value={tick ? tick.callsPerSecond.toFixed(2) : "…"} foot="last minute" />
        <StatTile label="Errors / s" value={tick ? tick.errorsPerSecond.toFixed(2) : "…"} foot="last minute" />
        <StatTile label="Latency p95" value={tick ? ms(tick.p95Ms) : "…"} foot="last minute" />
      </div>
      <Card title="Incoming requests" hint={`newest first · last ${MAX_ROWS}`} flush>
        {events.length === 0 ? (
          <div className="empty">Waiting for requests…</div>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Time</th>
                  <th>Method</th>
                  <th>Target</th>
                  <th>Client</th>
                  <th>Status</th>
                  <th className="num">Duration</th>
                </tr>
              </thead>
              <tbody>
                {events.map(({ ev, fresh }) => (
                  <tr key={ev.eventId} className={fresh ? "fresh" : undefined}>
                    <td className="mono">{time(toDate(ev.time))}</td>
                    <td className="mono">{ev.method}</td>
                    <td>{ev.target || <span className="muted">–</span>}</td>
                    <td>
                      <ClientName name={ev.client?.name} inferred={ev.clientInferred} />
                      {ev.client?.version && <span className="muted small"> {ev.client.version}</span>}
                    </td>
                    <td><StatusBadge status={ev.status} /></td>
                    <td className="num">{ms(ev.durationMs)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Card>
    </div>
  );
}
