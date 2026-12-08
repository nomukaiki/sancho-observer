import { useCallback, useEffect, useState } from "react";
import {
  accountApi,
  getActiveOrg,
  getAdminToken,
  isUnauthenticated,
  setActiveOrg,
  setAdminToken,
  signInUrl,
  signOut,
  signOutUrlFrom,
} from "./api";
import { useRoute } from "./router";
import { Login } from "./pages/Login";
import { Servers } from "./pages/Servers";
import { ServerDetail } from "./pages/ServerDetail";
import { ORG_CHANGED, Settings } from "./pages/Settings";
import { DashboardView, Dashboards } from "./pages/Dashboards";
import { Onboarding } from "./pages/Onboarding";
import { Team } from "./pages/Team";
import { ErrorNotice } from "./components/ui";
import { Windmill } from "./components/Windmill";
import { ThemeSwitch } from "./components/ThemeSwitch";
import { BuildVersion } from "./components/BuildVersion";
import { Role, type GetCurrentUserResponse, type Invitation } from "./gen/sancho/account/v1/account_pb";

type Boot =
  | { state: "checking" }
  | { state: "login" }
  | { state: "redirecting" }
  // me is undefined when the account API failed for another reason; pages show their own errors.
  | { state: "ready"; me?: GetCurrentUserResponse; signOutUrl: string };

export function App() {
  const route = useRoute();
  const [boot, setBoot] = useState<Boot>({ state: "checking" });

  const load = useCallback(async () => {
    let signOutUrl = "";
    try {
      const me = await accountApi.getCurrentUser({}, { onHeader: (h) => (signOutUrl = signOutUrlFrom(h)) });
      // Keep the stored organization in step with the one the server used.
      if (!me.operator && me.organization && me.organization.id !== getActiveOrg()) setActiveOrg(me.organization.id);
      setBoot({ state: "ready", me, signOutUrl });
    } catch (err) {
      if (!isUnauthenticated(err)) return setBoot({ state: "ready", signOutUrl });
      const url = signInUrl(err);
      if (url && !getAdminToken()) {
        setBoot({ state: "redirecting" });
        window.location.assign(url);
      } else {
        setBoot({ state: "login" });
      }
    }
  }, []);
  useEffect(() => {
    load();
    window.addEventListener(ORG_CHANGED, load);
    return () => window.removeEventListener(ORG_CHANGED, load);
  }, [load]);

  if (boot.state === "checking" || boot.state === "redirecting") return null;
  if (boot.state === "login")
    return (
      <>
        <div className="login-theme"><ThemeSwitch /></div>
        <Login onDone={load} />
      </>
    );

  const me = boot.me;
  const isUser = !!me?.user && !me.operator;
  const doSignOut = async () => {
    if (getAdminToken()) {
      setAdminToken("");
      setBoot({ state: "login" });
      return;
    }
    await signOut(boot.signOutUrl);
    window.location.reload();
  };
  const switchOrg = (id: string) => {
    setActiveOrg(id);
    window.location.hash = "/";
    window.location.reload();
  };

  if (isUser && !me!.organization) {
    return (
      <>
        <TopBar section="" me={me} onSignOut={boot.signOutUrl ? doSignOut : undefined} />
        <Onboarding
          me={me!}
          onDone={(path) => {
            window.location.hash = path ?? "/";
            load();
          }}
        />
      </>
    );
  }

  const [section, id, tab] = route;
  const canSignOut = !!getAdminToken() || !!boot.signOutUrl;
  return (
    <>
      <TopBar section={section} me={me} showTeam={isUser} onSwitchOrg={switchOrg} onSignOut={canSignOut ? doSignOut : undefined} />
      {isUser && me!.invitations.length > 0 && <InvitationBanner invitations={me!.invitations} onJoined={switchOrg} />}
      {section === "settings" ? (
        <Settings />
      ) : section === "team" && isUser ? (
        <Team userId={me!.user!.id} isOwner={me!.role === Role.OWNER} />
      ) : section === "dashboards" ? (
        id ? <DashboardView id={id} /> : <Dashboards />
      ) : section === "servers" && id ? (
        <ServerDetail id={id} tab={tab ?? "overview"} />
      ) : (
        <Servers />
      )}
      <BuildVersion />
    </>
  );
}

function TopBar({
  section,
  me,
  showTeam,
  onSwitchOrg,
  onSignOut,
}: {
  section: string;
  me?: GetCurrentUserResponse;
  showTeam?: boolean;
  onSwitchOrg?: (id: string) => void;
  onSignOut?: () => void;
}) {
  const orgs = me?.memberships ?? [];
  const inApp = !!me?.organization || !me;
  return (
    <header className="topbar">
      <a href="#/" className="brand">
        <Windmill size={34} />
        <span>Sancho</span>
      </a>
      {inApp && (
        <nav>
          <a href="#/" className={!["settings", "dashboards", "team"].includes(section) ? "active" : undefined}>MCP servers</a>
          <a href="#/dashboards" className={section === "dashboards" ? "active" : undefined}>Dashboards</a>
          {showTeam && <a href="#/team" className={section === "team" ? "active" : undefined}>Team</a>}
          <a href="#/settings" className={section === "settings" ? "active" : undefined}>Settings</a>
        </nav>
      )}
      <div className="spacer" />
      <ThemeSwitch />
      {me?.organization && !me.operator && orgs.length > 1 && onSwitchOrg ? (
        <select aria-label="Organization" value={me.organization.id} onChange={(e) => onSwitchOrg(e.target.value)}>
          {orgs.map((m) => (
            <option key={m.organization?.id} value={m.organization?.id}>
              {m.organization?.name}
            </option>
          ))}
        </select>
      ) : (
        me?.organization && !me.operator && <span className="muted small">{me.organization.name}</span>
      )}
      {me?.user && !me.operator && <span className="muted small">{me.user.email}</span>}
      {onSignOut && (
        <button className="link small" onClick={onSignOut}>
          Sign out
        </button>
      )}
    </header>
  );
}

function InvitationBanner({ invitations, onJoined }: { invitations: Invitation[]; onJoined: (orgId: string) => void }) {
  const [error, setError] = useState<unknown>();
  const inv = invitations[0];
  const join = async () => {
    try {
      const r = await accountApi.acceptInvitation({ id: inv.id });
      onJoined(r.organization?.id ?? "");
    } catch (err) {
      setError(err);
    }
  };
  return (
    <div className="banner">
      <span>
        {inv.inviter} invited you to join <strong>{inv.organization?.name}</strong>
        {invitations.length > 1 ? ` (and ${invitations.length - 1} more)` : ""}.
      </span>
      <button className="primary small" onClick={join}>
        Join
      </button>
      <ErrorNotice error={error} />
    </div>
  );
}
