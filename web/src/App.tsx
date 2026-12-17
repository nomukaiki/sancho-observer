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
import { ErrorNotice } from "./components/ui";
import { Windmill } from "./components/Windmill";
import { ThemeSwitch } from "./components/ThemeSwitch";
import { BuildVersion } from "./components/BuildVersion";
import { UserMenu } from "./components/UserMenu";
import { Usage } from "./pages/Usage";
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
      <TopBar section={section} me={me} onSwitchOrg={switchOrg} onSignOut={canSignOut ? doSignOut : undefined} />
      {isUser && me!.invitations.length > 0 && <InvitationBanner invitations={me!.invitations} onJoined={switchOrg} />}
      {me?.storageQuota?.notice && (
        <div className="banner warning" role="status">
          <span>{me.storageQuota.notice}</span>
          <a href="#/usage">See usage</a>
        </div>
      )}
      {section === "settings" || section === "team" ? (
        <Settings me={me} section={section === "team" ? "people" : id} onChanged={load} onLeft={() => switchOrg("")} />
      ) : section === "usage" ? (
        <Usage me={me} />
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

const TWO_WEEKS_MS = 14 * 24 * 3600 * 1000;

/** Admins of a new or one-person team see "Add users" in the top bar. */
function addUsersLink(me?: GetCurrentUserResponse): { label: string; url: string } | undefined {
  const top = me?.accountMenu?.topLink;
  if (top) return { label: top.label, url: top.url };
  if (!me?.organization || me.operator || me.role !== Role.OWNER) return undefined;
  const created = me.organization.createTime ? Number(me.organization.createTime.seconds) * 1000 : 0;
  const young = created > 0 && Date.now() - created < TWO_WEEKS_MS;
  if ((me.usage?.members ?? 0) < 2 || young) return { label: "Add users", url: "#/settings/people" };
  return undefined;
}

function TopBar({
  section,
  me,
  onSwitchOrg,
  onSignOut,
}: {
  section: string;
  me?: GetCurrentUserResponse;
  onSwitchOrg?: (id: string) => void;
  onSignOut?: () => void;
}) {
  const orgs = me?.memberships ?? [];
  const inApp = !!me?.organization || !me;
  const isUser = !!me?.user && !me.operator;
  // Self-hosted deployments with several organizations keep the switcher; where the address
  // picks the team, the person's menu lists their other teams instead.
  const switcher = isUser && !!me?.organization && !me.organizationPinned && orgs.length > 1 && !!onSwitchOrg;
  const add = addUsersLink(me);
  return (
    <header className="topbar">
      <a href="#/" className="brand">
        <Windmill size={34} />
        <span>Sancho</span>
      </a>
      {inApp && (
        <nav>
          <a href="#/" className={!["settings", "dashboards", "team", "usage"].includes(section) ? "active" : undefined}>MCP servers</a>
          <a href="#/dashboards" className={section === "dashboards" ? "active" : undefined}>Dashboards</a>
          <a href="#/usage" className={section === "usage" ? "active" : undefined}>Usage</a>
          <a href="#/settings" className={section === "settings" || section === "team" ? "active" : undefined}>Settings</a>
        </nav>
      )}
      <div className="spacer" />
      {add && (
        <a className="top-link" href={add.url}>
          {add.label}
        </a>
      )}
      <ThemeSwitch />
      {switcher ? (
        <select aria-label="Organization" value={me!.organization!.id} onChange={(e) => onSwitchOrg!(e.target.value)}>
          {orgs.map((m) => (
            <option key={m.organization?.id} value={m.organization?.id}>
              {m.organization?.name}
            </option>
          ))}
        </select>
      ) : (
        isUser &&
        me?.organization && (
          <span className="team-name">
            {me.teamIconUrl && <img className="team-logo" src={me.teamIconUrl} alt="" width={22} height={22} />}
            {me.organization.name}
          </span>
        )
      )}
      {isUser ? (
        <UserMenu me={me!} onSignOut={onSignOut} />
      ) : (
        onSignOut && (
          <button className="link small" onClick={onSignOut}>
            Sign out
          </button>
        )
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
