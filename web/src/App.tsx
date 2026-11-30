import { useEffect, useState } from "react";
import { getAdminToken, isUnauthenticated, serversApi, setAdminToken } from "./api";
import { useRoute } from "./router";
import { Login } from "./pages/Login";
import { Servers } from "./pages/Servers";
import { ServerDetail } from "./pages/ServerDetail";
import { Settings } from "./pages/Settings";
import { DashboardView, Dashboards } from "./pages/Dashboards";

export function App() {
  const route = useRoute();
  const [auth, setAuth] = useState<"checking" | "ok" | "login">("checking");

  useEffect(() => {
    serversApi.listServers({}).then(
      () => setAuth("ok"),
      (err) => setAuth(isUnauthenticated(err) ? "login" : "ok"), // other errors are shown by the pages
    );
  }, []);

  if (auth === "checking") return null;
  if (auth === "login") return <Login onDone={() => setAuth("ok")} />;

  const [section, id, tab] = route;
  return (
    <>
      <header className="topbar">
        <a href="#/" className="brand">
          <svg width="22" height="22" viewBox="0 0 32 32" aria-hidden>
            <rect width="32" height="32" rx="7" fill="var(--accent)" />
            <path d="M8 22l5-8 5 5 6-10" stroke="white" strokeWidth="3" fill="none" strokeLinecap="round" strokeLinejoin="round" />
          </svg>
          Sancho
        </a>
        <nav>
          <a href="#/" className={section !== "settings" && section !== "dashboards" ? "active" : undefined}>MCP servers</a>
          <a href="#/dashboards" className={section === "dashboards" ? "active" : undefined}>Dashboards</a>
          <a href="#/settings" className={section === "settings" ? "active" : undefined}>Settings</a>
        </nav>
        <div className="spacer" />
        {getAdminToken() && (
          <button className="link small" onClick={() => { setAdminToken(""); setAuth("login"); }}>
            Sign out
          </button>
        )}
      </header>
      {section === "settings" ? (
        <Settings />
      ) : section === "dashboards" ? (
        id ? <DashboardView id={id} /> : <Dashboards />
      ) : section === "servers" && id ? (
        <ServerDetail id={id} tab={tab ?? "overview"} />
      ) : (
        <Servers />
      )}
    </>
  );
}
