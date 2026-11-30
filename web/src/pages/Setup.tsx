import { useState } from "react";
import { serversApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import type { CreateTokenResponse, McpServer } from "../gen/sancho/monitor/v1/servers_pb";
import { Card, ErrorNotice } from "../components/ui";
import { TokenReveal } from "./Servers";
import { navigate } from "../router";

export function Setup({ server, onChanged }: { server: McpServer; onChanged: () => void }) {
  const tokens = useAsync(() => serversApi.listTokens({ serverId: server.id }), [server.id]);
  const [created, setCreated] = useState<CreateTokenResponse | null>(null);
  const [error, setError] = useState<unknown>();
  const [tokenName, setTokenName] = useState("");

  const createToken = async () => {
    setError(undefined);
    try {
      setCreated(await serversApi.createToken({ serverId: server.id, name: tokenName || "rotation" }));
      setTokenName("");
      tokens.reload();
    } catch (err) {
      setError(err);
    }
  };
  const revoke = async (id: string, label: string) => {
    if (!confirm(`Revoke token ${label}? MCP servers using it stop reporting within about a minute.`)) return;
    try {
      await serversApi.revokeToken({ id });
      tokens.reload();
    } catch (err) {
      setError(err);
    }
  };

  return (
    <div className="stack">
      <Card title="Connect your MCP server">
        <ol className="muted" style={{ margin: 0, paddingLeft: 18 }}>
          <li>Add the Sancho SDK to the MCP server (TypeScript / Python, coming next).</li>
          <li>
            Set <code>SANCHO_TOKEN</code> (an ingest token below) and <code>SANCHO_ENDPOINT</code> (the collector URL) in the
            MCP server's environment.
          </li>
          <li>Requests appear in the Live tab within a couple of seconds.</li>
        </ol>
      </Card>

      {created && <TokenReveal created={created} onClose={() => setCreated(null)} />}
      <ErrorNotice error={error || tokens.error} />

      <Card title="Ingest tokens" hint="write-only: a token can send events, not read them" flush>
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Name</th>
                <th>Token</th>
                <th>Created</th>
                <th>State</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {tokens.data?.tokens.map((t) => (
                <tr key={t.id}>
                  <td>{t.name || "–"}</td>
                  <td className="mono">{t.displayPrefix}_…</td>
                  <td className="muted">{toDate(t.createTime)?.toLocaleString()}</td>
                  <td>{t.revokeTime ? <span className="badge neutral">revoked</span> : <span className="badge good">active</span>}</td>
                  <td className="num">
                    {!t.revokeTime && (
                      <button className="danger" onClick={() => revoke(t.id, t.displayPrefix)}>
                        Revoke
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        <div className="row" style={{ padding: 16 }}>
          <input placeholder="Token name (optional)" value={tokenName} onChange={(e) => setTokenName(e.target.value)} maxLength={200} />
          <button onClick={createToken}>Create token</button>
        </div>
      </Card>

      <ServerEdit server={server} onChanged={onChanged} />
    </div>
  );
}

function ServerEdit({ server, onChanged }: { server: McpServer; onChanged: () => void }) {
  const [name, setName] = useState(server.name);
  const [url, setUrl] = useState(server.url);
  const [error, setError] = useState<unknown>();
  const [saved, setSaved] = useState(false);

  const save = async (e: React.FormEvent) => {
    e.preventDefault();
    setError(undefined);
    setSaved(false);
    try {
      await serversApi.updateServer({ id: server.id, name, url });
      setSaved(true);
      onChanged();
    } catch (err) {
      setError(err);
    }
  };
  const remove = async () => {
    if (!confirm(`Delete ${server.name}? Its tokens are revoked immediately. Stored events age out with retention.`)) return;
    try {
      await serversApi.deleteServer({ id: server.id });
      navigate("/");
    } catch (err) {
      setError(err);
    }
  };

  return (
    <Card title="Server details">
      <form className="form" onSubmit={save}>
        <label className="field">
          Name
          <input value={name} onChange={(e) => setName(e.target.value)} required maxLength={200} />
        </label>
        <label className="field">
          Reference URL
          <input value={url} onChange={(e) => setUrl(e.target.value)} type="url" />
        </label>
        <div className="muted small">Server id <code>{server.id}</code></div>
        <ErrorNotice error={error} />
        {saved && <div className="notice success">Saved</div>}
        <div className="row">
          <button className="primary">Save</button>
          <div style={{ flex: 1 }} />
          <button type="button" className="danger" onClick={remove}>
            Delete server
          </button>
        </div>
      </form>
    </Card>
  );
}
