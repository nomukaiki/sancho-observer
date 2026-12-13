import { useState } from "react";
import { serversApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import type {
  CreateTokenResponse,
  IngestToken,
  McpServer,
} from "../gen/sancho/monitor/v1/servers_pb";
import { Card, ErrorNotice } from "../components/ui";
import { ConnectSteps } from "./Connect";
import { navigate } from "../router";

export function Setup({
  server,
  onChanged,
}: {
  server: McpServer;
  onChanged: () => void;
}) {
  const tokens = useAsync(
    () => serversApi.listTokens({ serverId: server.id }),
    [server.id],
  );
  const [created, setCreated] = useState<CreateTokenResponse | null>(null);
  const [error, setError] = useState<unknown>();

  const createToken = async () => {
    setCreated(
      await serversApi.createToken({ serverId: server.id, name: "setup" }),
    );
    tokens.reload();
  };
  const revoke = async (id: string, label: string) => {
    if (
      !confirm(
        `Revoke token ${label}? MCP servers using it stop reporting within about a minute.`,
      )
    )
      return;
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
        <ol className="setup-steps">
          <ConnectSteps
            server={server}
            token={created?.tokenSecret}
            onCreateToken={createToken}
          />
        </ol>
      </Card>

      <ErrorNotice error={error || tokens.error} />

      <Card
        title="Ingest tokens"
        hint="write-only: a token can send events, not read them."
        flush
      >
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Name</th>
                <th>Token</th>
                <th>Created</th>
                <th>Last used</th>
                <th>State</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {tokens.data?.tokens.map((t) => {
                const state = tokenState(t);
                return (
                  <tr key={t.id}>
                    <td>{t.name || "–"}</td>
                    <td className="mono">{t.displayPrefix}_…</td>
                    <td className="muted">
                      {toDate(t.createTime)?.toLocaleString()}
                    </td>
                    <td className="muted">
                      {toDate(t.lastUseTime)?.toLocaleString() ?? "never"}
                    </td>
                    <td>
                      <span
                        className={`badge ${state.active ? "good" : "neutral"}`}
                      >
                        {state.label}
                      </span>
                      {state.until && (
                        <div className="muted">{state.until}</div>
                      )}
                    </td>
                    <td className="num">
                      {state.revocable && (
                        <button
                          className="danger"
                          onClick={() => revoke(t.id, t.displayPrefix)}
                        >
                          Revoke
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </Card>

      <ServerEdit server={server} onChanged={onChanged} />
    </div>
  );
}

// tokenState describes a token for the table: expired, revoked, or active (possibly until a
// scheduled revocation or expiry).
function tokenState(t: IngestToken): {
  label: string;
  active: boolean;
  revocable: boolean;
  until?: string;
} {
  const now = Date.now();
  const revoke = toDate(t.revokeTime);
  const expire = toDate(t.expireTime);
  if (revoke && revoke.getTime() <= now)
    return { label: "revoked", active: false, revocable: false };
  if (expire && expire.getTime() <= now)
    return { label: "expired", active: false, revocable: false };
  if (revoke)
    return {
      label: "active",
      active: true,
      revocable: true,
      until: `works until ${revoke.toLocaleString()}, then revoked`,
    };
  if (expire)
    return {
      label: "active",
      active: true,
      revocable: true,
      until: `expires ${expire.toLocaleString()}`,
    };
  return { label: "active", active: true, revocable: true };
}

function ServerEdit({
  server,
  onChanged,
}: {
  server: McpServer;
  onChanged: () => void;
}) {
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
    if (
      !confirm(
        `Delete ${server.name}? Its tokens are revoked immediately. Stored events age out with retention.`,
      )
    )
      return;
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
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            required
            maxLength={200}
          />
        </label>
        <label className="field">
          Reference URL
          <input
            value={url}
            onChange={(e) => setUrl(e.target.value)}
            type="url"
          />
        </label>
        <div className="muted small">
          Server id <code>{server.id}</code>
        </div>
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
