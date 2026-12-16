import { useEffect, useRef, useState } from "react";
import { Role, type GetCurrentUserResponse } from "../gen/sancho/account/v1/account_pb";

function Tick() {
  return (
    <svg width="14" height="14" viewBox="0 0 14 14" aria-label="Current team">
      <path d="M3 7.5 6 10.5 11 4" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

/** Whether a link leaves the web app (a deployment's account site), so it is not a hash route. */
const external = (url: string) => /^https?:\/\//.test(url);

/**
 * The menu under the person's name at the top right: who they are, the team with an Admin
 * link to Settings for admins, their other teams, the deployment's links (Create a team,
 * profile, ...) and Sign out.
 */
export function UserMenu({ me, onSignOut }: { me: GetCurrentUserResponse; onSignOut?: () => void }) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const close = () => setOpen(false);
    window.addEventListener("hashchange", close);
    return () => window.removeEventListener("hashchange", close);
  }, []);
  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent | KeyboardEvent) => {
      if (e instanceof KeyboardEvent ? e.key === "Escape" : !ref.current?.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("mousedown", close);
    document.addEventListener("keydown", close);
    return () => {
      document.removeEventListener("mousedown", close);
      document.removeEventListener("keydown", close);
    };
  }, [open]);

  const user = me.user;
  const name = user?.name || user?.email || "Operator";
  const menu = me.accountMenu;
  const teams = menu?.teams ?? [];
  const isAdmin = me.operator || me.role === Role.OWNER;
  return (
    <div className="user-menu" ref={ref}>
      <button className="user-button" aria-haspopup="menu" aria-expanded={open} onClick={() => setOpen(!open)}>
        <span className="avatar" aria-hidden>
          {(name.trim()[0] ?? "?").toUpperCase()}
        </span>
        <span className="user-name">{name}</span>
        <svg width="12" height="12" viewBox="0 0 12 12" aria-hidden>
          <path d="M3 4.5 6 7.5 9 4.5" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      </button>
      {open && (
        <div className="user-pop" role="menu">
          <div className="user-pop-head">
            <strong>{name}</strong>
            {user?.name && user.email && <div className="muted small">{user.email}</div>}
            {me.organization && (
              <div className="small user-team">
                <span>{me.organization.name}</span>
                {isAdmin && (
                  <a role="menuitem" href="#/settings" onClick={() => setOpen(false)}>
                    Admin
                  </a>
                )}
              </div>
            )}
          </div>
          {teams.length > 1 && (
            <>
              <hr />
              <div className="user-pop-label">Switch team</div>
              {teams.map((t) => (
                <a key={t.url} role="menuitem" href={t.url} className={t.current ? "current" : undefined} aria-current={t.current || undefined}>
                  <span>{t.name}</span>
                  {t.current ? <Tick /> : <span className="muted small">{t.role === Role.OWNER ? "Admin" : "Member"}</span>}
                </a>
              ))}
            </>
          )}
          {menu && menu.links.length > 0 && <hr />}
          {menu?.links.map((l) => (
            <a key={l.url + l.label} role="menuitem" href={l.url} rel={external(l.url) ? "noopener" : undefined}>
              {l.label}
            </a>
          ))}
          {onSignOut && (
            <>
              <hr />
              <button role="menuitem" className="link" onClick={onSignOut}>
                Sign out
              </button>
            </>
          )}
        </div>
      )}
    </div>
  );
}
