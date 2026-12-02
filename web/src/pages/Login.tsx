import { useState } from "react";
import { Windmill } from "../components/Windmill";
import { serversApi, setAdminToken, errorMessage, isUnauthenticated } from "../api";

export function Login({ onDone }: { onDone: () => void }) {
  const [token, setToken] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError("");
    setAdminToken(token.trim());
    try {
      await serversApi.listServers({});
      onDone();
    } catch (err) {
      setAdminToken("");
      setError(isUnauthenticated(err) ? "That token was not accepted." : errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <main className="login">
      <div className="login-mark"><Windmill size={96} spin /></div>
      <div className="card">
        <h1 style={{ marginBottom: 6 }}>Sign in to Sancho</h1>
        <p className="muted" style={{ marginTop: 0 }}>
          Enter the admin token configured on the monitor service (<code>SANCHO_ADMIN_TOKEN</code>).
        </p>
        <form className="form" onSubmit={submit}>
          <label className="field">
            Admin token
            <input type="password" value={token} onChange={(e) => setToken(e.target.value)} autoFocus required />
          </label>
          {error && <div className="notice error">{error}</div>}
          <div>
            <button className="primary" disabled={busy || !token.trim()}>
              {busy ? "Checking…" : "Sign in"}
            </button>
          </div>
        </form>
      </div>
    </main>
  );
}
