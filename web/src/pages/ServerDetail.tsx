import { useEffect, useState } from "react";
import { serversApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import { ago } from "../format";
import { ErrorNotice } from "../components/ui";
import { Overview } from "./Overview";
import { Live } from "./Live";
import { Events } from "./Events";
import { Sessions } from "./Sessions";
import { Signals } from "./Signals";
import { AgentFeedback } from "./AgentFeedback";
import { Companion } from "./Companion";
import { Experiments } from "./Experiments";
import { Setup } from "./Setup";
import { Usability } from "./Usability";

const TABS = [
  ["overview", "Overview"],
  ["live", "Live"],
  ["events", "Events"],
  ["usability", "Usability"],
  ["sessions", "Sessions"],
  ["feedback", "Agent feedback"],
  ["experiments", "Experiments"],
  ["signals", "Clients & ratings"],
  ["companion", "Agent companion"],
  ["setup", "Setup & tokens"],
] as const;

export function ServerDetail({ id, tab }: { id: string; tab: string }) {
  const srv = useAsync(() => serversApi.getServer({ id }), [id]);
  const s = srv.data?.server;
  // The header's "Last event" must not go stale while the page stays open: re-read the server
  // every minute, re-render the relative time, and take newer events from the Live stream.
  const [liveLast, setLiveLast] = useState<Date>();
  const [, setNow] = useState(0);
  const { reload } = srv;
  useEffect(() => setLiveLast(undefined), [id]);
  useEffect(() => {
    const render = setInterval(() => setNow((n) => n + 1), 10_000);
    const refetch = setInterval(reload, 60_000);
    return () => {
      clearInterval(render);
      clearInterval(refetch);
    };
  }, [reload]);
  const stored = toDate(s?.lastEventTime);
  const lastEvent = liveLast && (!stored || liveLast > stored) ? liveLast : stored;
  return (
    <main className="fluid">
      <div className="page-head">
        <a href="#/" className="muted">MCP servers</a>
        <span className="muted">/</span>
        <h1>{s?.name ?? "…"}</h1>
        {s?.url && (
          <a href={s.url} target="_blank" rel="noreferrer" className="small">
            {s.url}
          </a>
        )}
        <div style={{ flex: 1 }} />
        {s && <span className="muted small">Last event {ago(lastEvent)}</span>}
      </div>
      <ErrorNotice error={srv.error} />
      <nav className="tabs">
        {TABS.map(([k, label]) => (
          <a key={k} href={`#/servers/${id}/${k}`} className={tab === k ? "active" : undefined}>
            {label}
          </a>
        ))}
      </nav>
      {tab === "overview" && <Overview serverId={id} />}
      {tab === "live" && <Live serverId={id} onEvent={setLiveLast} />}
      {tab === "events" && <Events serverId={id} />}
      {tab === "usability" && <Usability serverId={id} />}
      {tab === "sessions" && <Sessions serverId={id} />}
      {tab === "feedback" && <AgentFeedback serverId={id} />}
      {tab === "experiments" && <Experiments serverId={id} />}
      {tab === "signals" && <Signals serverId={id} />}
      {tab === "companion" && <Companion serverId={id} />}
      {tab === "setup" && s && <Setup server={s} onChanged={srv.reload} />}
    </main>
  );
}
