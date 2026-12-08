import { useEffect, useState } from "react";
import { serversApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import { ago } from "../format";
import { navigate } from "../router";
import { Card, CopyButton, ErrorNotice } from "../components/ui";
import type { CreateServerResponse } from "../gen/sancho/monitor/v1/servers_pb";
import { agentSetupPrompt, connectCommand, mcpUrl } from "../agentPrompt";
import { ConnectSteps, Step } from "./Connect";

export function Servers() {
  const list = useAsync(() => serversApi.listServers({}), []);
  const [showForm, setShowForm] = useState(false);

  // While the add card is open, an agent may register the server through the Sancho MCP
  // server: refresh the list so it shows up here.
  const reload = list.reload;
  useEffect(() => {
    if (!showForm) return;
    const id = setInterval(reload, 5000);
    return () => clearInterval(id);
  }, [showForm, reload]);

  return (
    <main>
      <div className="page-head">
        <h1>MCP servers</h1>
        <span className="sub">{list.data ? `${list.data.servers.length} registered` : ""}</span>
        <div style={{ flex: 1 }} />
        {!showForm && (
          <button className="primary" onClick={() => setShowForm(true)}>
            Add MCP server
          </button>
        )}
      </div>

      <div className="stack">
        {showForm && (
          <AddServer
            onClose={() => setShowForm(false)}
            onCreated={() => list.reload()}
          />
        )}
        <ErrorNotice error={list.error} />
        <Card flush>
          {list.data && list.data.servers.length === 0 ? (
            <div className="empty">No MCP servers yet. Add one to get an ingest token.</div>
          ) : (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>Name</th>
                    <th>Reference URL</th>
                    <th>Last event</th>
                    <th>Registered</th>
                  </tr>
                </thead>
                <tbody>
                  {list.data?.servers.map((s) => (
                    <tr key={s.id} className="clickable" onClick={() => navigate(`/servers/${s.id}/overview`)}>
                      <td>
                        <a href={`#/servers/${s.id}/overview`}>{s.name}</a>
                      </td>
                      <td className="muted">
                        {s.url ? (
                          <a href={s.url} target="_blank" rel="noreferrer" onClick={(e) => e.stopPropagation()}>
                            {s.url}
                          </a>
                        ) : (
                          "–"
                        )}
                      </td>
                      <td>{s.lastEventTime ? ago(toDate(s.lastEventTime)) : <span className="muted">no data yet</span>}</td>
                      <td className="muted">{toDate(s.createTime)?.toLocaleDateString()}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </Card>
      </div>
    </main>
  );
}

/**
 * The "Add MCP server" card: four numbered steps on one card. The person names the server,
 * copies the ingest token and endpoint into the server's environment themselves (the token
 * is shown once, to them only), adds the SDK, and sees the first event arrive. Handing the
 * whole job to a coding agent stays available as a secondary option.
 */
export function AddServer({
  onCreated,
  onClose,
  closeLabel = "Close",
  doneLabel = "Done",
  onOpen = (id) => navigate(`/servers/${id}/overview`),
}: {
  onCreated?: (r: CreateServerResponse) => void;
  onClose: () => void;
  closeLabel?: string;
  doneLabel?: string;
  onOpen?: (serverId: string) => void;
}) {
  const [created, setCreated] = useState<CreateServerResponse | null>(null);
  const [useAgent, setUseAgent] = useState(false);
  const server = created?.server;

  return (
    <Card
      title="Add MCP server"
      hint={
        !created && (
          <button type="button" className="link" onClick={() => setUseAgent((v) => !v)}>
            {useAgent ? "Set it up myself" : "Let a coding agent do it"}
          </button>
        )
      }
    >
      {useAgent && !created ? (
        <AgentSetup onCancel={onClose} />
      ) : (
        <div className="stack">
          <ol className="setup-steps">
            <Step n={1} title="Name your server" state={created ? "done" : "on"}>
              {server ? (
                <div className="muted">
                  <strong className="ink">{server.name}</strong>
                  {server.url && <> · {server.url}</>}
                </div>
              ) : (
                <NameForm
                  onCreated={(r) => {
                    setCreated(r);
                    onCreated?.(r);
                  }}
                />
              )}
            </Step>
            <ConnectSteps server={server} first={2} token={created?.tokenSecret} onOpen={onOpen} />
          </ol>
          <div className="row">
            <button type="button" onClick={onClose}>
              {created ? doneLabel : closeLabel}
            </button>
          </div>
        </div>
      )}
    </Card>
  );
}

function NameForm({ onCreated }: { onCreated: (r: CreateServerResponse) => void }) {
  const [name, setName] = useState("");
  const [url, setUrl] = useState("");
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(undefined);
    try {
      onCreated(await serversApi.createServer({ name, url }));
    } catch (err) {
      setError(err);
      setBusy(false);
    }
  };
  return (
    <form className="form" onSubmit={submit}>
      <div className="name-row">
        <label className="field">
          Name
          <input value={name} onChange={(e) => setName(e.target.value)} placeholder="Issue tracker MCP" required maxLength={200} autoFocus />
        </label>
        <label className="field">
          Repository or docs URL (optional)
          <input value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://github.com/acme/issue-mcp" type="url" />
        </label>
      </div>
      <ErrorNotice error={error} />
      <div className="row">
        <button className="primary" disabled={busy || !name.trim()}>
          {busy ? "Creating…" : "Create token"}
        </button>
      </div>
    </form>
  );
}

function AgentSetup({ onCancel }: { onCancel: () => void }) {
  const url = mcpUrl();
  const prompt = agentSetupPrompt(url);
  return (
    <ol className="setup-steps">
      <Step n={1} title="Connect Sancho to your coding agent" state="on">
        <div className="secret">
          <code>{connectCommand(url)}</code>
          <CopyButton text={connectCommand(url)} />
        </div>
        <p className="muted small">
          That is the Claude Code command; in other agents add <code>{url}</code> as a remote MCP server. Sign in when the
          browser opens and approve all permissions.
        </p>
      </Step>
      <Step n={2} title="Paste this prompt into the agent that works on your server's code" state="on">
        <div className="row" style={{ gap: 12 }}>
          <CopyButton className="primary" text={prompt} label="Copy prompt" />
          <span className="muted small">It registers the server here and stores the token in the server's environment.</span>
        </div>
        <details>
          <summary className="muted small">Show the prompt</summary>
          <pre className="block" style={{ whiteSpace: "pre-wrap", marginTop: 10 }}>
            {prompt}
          </pre>
        </details>
      </Step>
      <Step n={3} title="Wait for it to appear in the list below" state="on">
        <p className="muted small" style={{ margin: 0 }}>
          If the agent can't write to where your server's environment lives, choose “Set it up myself” above: you get a token
          to copy.
        </p>
        <div className="row" style={{ marginTop: 12 }}>
          <button type="button" onClick={onCancel}>
            Close
          </button>
        </div>
      </Step>
    </ol>
  );
}
