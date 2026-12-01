import { useState } from "react";
import { serversApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import { ago } from "../format";
import { navigate } from "../router";
import { Card, CopyButton, ErrorNotice } from "../components/ui";
import type { CreateServerResponse } from "../gen/sancho/monitor/v1/servers_pb";

export function Servers() {
  const list = useAsync(() => serversApi.listServers({}), []);
  const [showForm, setShowForm] = useState(false);
  const [created, setCreated] = useState<CreateServerResponse | null>(null);

  return (
    <main>
      <div className="page-head">
        <h1>MCP servers</h1>
        <span className="sub">{list.data ? `${list.data.servers.length} registered` : ""}</span>
        <div style={{ flex: 1 }} />
        {!showForm && (
          <button className="primary" onClick={() => { setShowForm(true); setCreated(null); }}>
            Add MCP server
          </button>
        )}
      </div>

      <div className="stack">
        {showForm && (
          <AddServer
            onCancel={() => setShowForm(false)}
            onCreated={(r) => {
              setCreated(r);
              setShowForm(false);
              list.reload();
            }}
          />
        )}
        {created && <TokenReveal created={created} onClose={() => setCreated(null)} />}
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

export function AddServer({ onCreated, onCancel }: { onCreated: (r: CreateServerResponse) => void; onCancel: () => void }) {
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
    } finally {
      setBusy(false);
    }
  };
  return (
    <Card title="Add MCP server">
      <form className="form" onSubmit={submit}>
        <label className="field">
          Name
          <input value={name} onChange={(e) => setName(e.target.value)} placeholder="Issue tracker MCP" required maxLength={200} autoFocus />
        </label>
        <label className="field">
          Reference URL (optional)
          <input value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://github.com/acme/issue-mcp" type="url" />
        </label>
        <ErrorNotice error={error} />
        <div className="row">
          <button className="primary" disabled={busy || !name.trim()}>
            {busy ? "Creating…" : "Create and get token"}
          </button>
          <button type="button" onClick={onCancel}>
            Cancel
          </button>
        </div>
      </form>
    </Card>
  );
}

export function TokenReveal({
  created,
  onClose,
  onOpen = (id) => navigate(`/servers/${id}/overview`),
}: {
  created: { tokenSecret: string; server?: { id: string; name: string } };
  onClose: () => void;
  onOpen?: (serverId: string) => void;
}) {
  // Production (Caddy) serves the collector on the same origin; the plain compose setup
  // publishes it on port 8081 next to the UI on 8080 (or Vite on 5173).
  const { protocol, hostname, port, origin } = window.location;
  const endpoint = port === "8080" || port === "5173" ? `${protocol}//${hostname}:8081` : origin;
  const env = `SANCHO_TOKEN=${created.tokenSecret}\nSANCHO_ENDPOINT=${endpoint}`;
  return (
    <Card title={created.server ? `${created.server.name} is registered` : "New token"}>
      <div className="stack">
        <div className="notice success">Copy this token now. It is shown only once; Sancho stores only a hash of it.</div>
        <div className="secret">
          <code>{created.tokenSecret}</code>
          <CopyButton text={created.tokenSecret} />
        </div>
        <div>
          <h3>Environment of the MCP server</h3>
          <pre className="block">{env}</pre>
          <p className="muted small">
            <code>SANCHO_ENDPOINT</code> must be the collector address as your MCP servers reach it.
          </p>
        </div>
        <div className="row">
          {created.server && (
            <button className="primary" onClick={() => onOpen(created.server!.id)}>
              Open dashboard
            </button>
          )}
          <button onClick={onClose}>Done</button>
        </div>
      </div>
    </Card>
  );
}
