import { useState } from "react";
import { serversApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import type { CreateTokenResponse, McpServer } from "../gen/sancho/monitor/v1/servers_pb";
import { Card, CopyButton, ErrorNotice } from "../components/ui";
import { SDK_REPO, SDKS, sdkInstallPrompt, type Sdk } from "../sdkPrompt";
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
      <ConnectSdk server={server} />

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

const LANG_KEY = "sancho.sdkLanguage";

function savedLanguage(): Sdk["id"] {
  try {
    const v = localStorage.getItem(LANG_KEY);
    if (SDKS.some((s) => s.id === v)) return v as Sdk["id"];
  } catch {
    // storage unavailable: use the default
  }
  return "typescript";
}

function ConnectSdk({ server }: { server: McpServer }) {
  const [lang, setLang] = useState<Sdk["id"]>(savedLanguage);
  const sdk = SDKS.find((s) => s.id === lang) ?? SDKS[0];
  const prompt = sdkInstallPrompt(sdk, server);
  const choose = (id: Sdk["id"]) => {
    setLang(id);
    try {
      localStorage.setItem(LANG_KEY, id);
    } catch {
      // not remembered; fine
    }
  };

  return (
    <Card title="Connect your MCP server">
      <div className="stack">
        <div className="segmented" role="tablist" aria-label="Language of the MCP server" style={{ flexWrap: "wrap", alignSelf: "flex-start" }}>
          {SDKS.map((s) => (
            <button
              key={s.id}
              type="button"
              role="tab"
              aria-selected={s.id === lang}
              className={s.id === lang ? "on" : ""}
              onClick={() => choose(s.id)}
            >
              {s.label}
            </button>
          ))}
        </div>
        <p className="muted" style={{ margin: 0 }}>
          Paste this prompt into the coding agent that works on the MCP server's code (Claude Code, Cursor, …). It installs{" "}
          <code>{sdk.pkg}</code>, adds one line to the server and sets <code>SANCHO_TOKEN</code> and <code>SANCHO_ENDPOINT</code>{" "}
          in its environment. Requests then appear in the Live tab within a couple of seconds.
        </p>
        <div>
          <div className="row" style={{ justifyContent: "space-between", marginBottom: 8 }}>
            <h3 style={{ margin: 0 }}>Prompt</h3>
            <CopyButton text={prompt} />
          </div>
          <pre className="block" style={{ whiteSpace: "pre-wrap" }}>
            {prompt}
          </pre>
        </div>
        <details>
          <summary className="muted small">Do it by hand</summary>
          <ol className="muted small" style={{ paddingLeft: 18 }}>
            <li>
              Install: <code>{sdk.install}</code>
            </li>
            <li>
              {sdk.instrument}
              <pre className="block" style={{ whiteSpace: "pre-wrap" }}>
                {sdk.example}
              </pre>
            </li>
            <li>
              Set <code>SANCHO_TOKEN</code> (create an ingest token below) and <code>SANCHO_ENDPOINT</code> (the collector URL) in
              the MCP server's environment.
            </li>
          </ol>
          <p className="muted small">
            Docs: <a href={`${SDK_REPO}/tree/main/sdk/${sdk.id}`}>{`sdk/${sdk.id}`}</a>
          </p>
        </details>
      </div>
    </Card>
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
