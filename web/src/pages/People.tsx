import { useState } from "react";
import { accountApi, errorMessage, toDate } from "../api";
import { useAsync } from "../useAsync";
import { Card, CopyButton, ErrorNotice } from "../components/ui";
import { Role, type GetCurrentUserResponse, type Invitation, type Member } from "../gen/sancho/account/v1/account_pb";

/** What an invitee opens: the deployment's invitation page, else the web UI's sign-in. */
export const invitationLink = (inv?: Invitation) => inv?.url || `${window.location.origin}/`;

const roleName = (r?: Role) => (r === Role.OWNER ? "Admin" : r === Role.MEMBER ? "Member" : "–");

const days = (inv?: Invitation) => {
  const c = toDate(inv?.createTime)?.getTime();
  const x = toDate(inv?.expireTime)?.getTime();
  return c && x ? Math.round((x - c) / 86400000) : 14;
};

/**
 * Settings > People: the join link, Add users, then the team's users. Admins manage people;
 * members see the list and can leave.
 */
export function People({ me, onLeft }: { me: GetCurrentUserResponse; onLeft: () => void }) {
  const isAdmin = me.role === Role.OWNER;
  const members = useAsync(() => accountApi.listMembers({}), []);
  const invitations = useAsync(() => (isAdmin ? accountApi.listInvitations({}) : Promise.resolve(undefined)), [isAdmin]);
  const [error, setError] = useState<unknown>();
  const list = members.data?.members ?? [];
  const admins = list.filter((m) => m.role === Role.OWNER).length;
  const userId = me.user?.id;

  const act = async (f: () => Promise<unknown>) => {
    setError(undefined);
    try {
      await f();
      members.reload();
      invitations.reload();
    } catch (err) {
      setError(err);
    }
  };
  const remove = (m: Member) =>
    confirm(`Remove ${m.user?.email} from ${me.organization?.name}? They lose access right away; servers and dashboards stay with the team.`) &&
    act(() => accountApi.removeMember({ userId: m.user!.id }));
  const setRole = (m: Member, role: Role) =>
    (role === Role.OWNER || m.user?.id !== userId || confirm("Stop being an admin of this team? Another admin can make you one again.")) &&
    act(() => accountApi.setMemberRole({ userId: m.user!.id, role }));
  const leave = async () => {
    if (!confirm(`Leave ${me.organization?.name}? You lose access right away.`)) return;
    setError(undefined);
    try {
      await accountApi.leaveOrganization({});
      onLeft();
    } catch (err) {
      setError(err);
    }
  };
  const revoke = (i: Invitation) => confirm(`Withdraw the invitation to ${i.email}?`) && act(() => accountApi.revokeInvitation({ id: i.id }));
  const pending = invitations.data?.invitations ?? [];

  return (
    <>
      {isAdmin && me.joinLinks && <JoinLinkCard />}
      {isAdmin && <InviteForm onInvited={() => invitations.reload()} />}
      <Card title="Users" hint={members.data ? `${list.length} ${list.length === 1 ? "person" : "people"}` : undefined} flush>
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Name</th>
                <th>E-mail</th>
                <th>Role</th>
                <th>Joined</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.map((m) => {
                const self = m.user?.id === userId;
                const lastAdmin = m.role === Role.OWNER && admins <= 1;
                return (
                  <tr key={m.user?.id}>
                    <td>
                      {m.user?.name || "–"}
                      {self && <span className="muted small"> (you)</span>}
                    </td>
                    <td className="muted">{m.user?.email}</td>
                    <td>
                      <span className={`badge ${m.role === Role.OWNER ? "accent" : "neutral"}`}>{roleName(m.role)}</span>
                    </td>
                    <td className="muted">{toDate(m.joinTime)?.toLocaleDateString()}</td>
                    <td className="num">
                      <span className="row" style={{ justifyContent: "flex-end" }}>
                        {isAdmin && !lastAdmin && m.role === Role.OWNER && (
                          <button className="small" onClick={() => setRole(m, Role.MEMBER)}>
                            Make member
                          </button>
                        )}
                        {isAdmin && m.role === Role.MEMBER && (
                          <button className="small" onClick={() => setRole(m, Role.OWNER)}>
                            Make admin
                          </button>
                        )}
                        {isAdmin && !self && !lastAdmin && (
                          <button className="danger small" onClick={() => remove(m)}>
                            Remove
                          </button>
                        )}
                        {self && !lastAdmin && (
                          <button className="small" onClick={leave}>
                            Leave team
                          </button>
                        )}
                        {self && lastAdmin && list.length > 1 && <span className="muted small">Make someone else an admin to leave</span>}
                      </span>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </Card>
      {isAdmin && pending.length > 0 && (
        <Card title="Pending invitations" hint="They join when they sign in with the invited address" flush>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>E-mail</th>
                  <th>Role</th>
                  <th>Invited by</th>
                  <th>Expires</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {pending.map((i) => (
                  <tr key={i.id}>
                    <td>{i.email}</td>
                    <td>{roleName(i.role)}</td>
                    <td className="muted">{i.inviter}</td>
                    <td className="muted">
                      {toDate(i.expireTime)?.toLocaleDateString()}
                      {i.emailTime && " · e-mailed"}
                    </td>
                    <td className="num">
                      <CopyButton text={invitationLink(i)} label="Copy link" className="small" />{" "}
                      <button className="small" onClick={() => revoke(i)}>
                        Withdraw
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>
      )}
      <ErrorNotice error={error ?? members.error ?? invitations.error} />
      {!isAdmin && <p className="muted small">Only admins add people, remove them and change roles.</p>}
    </>
  );
}

/** Add users: one person, by e-mail, as a member or (ticked) an admin. */
export function InviteForm({ onInvited, title = "Add users" }: { onInvited: (email: string) => void; title?: string }) {
  const [email, setEmail] = useState("");
  const [admin, setAdmin] = useState(false);
  const [sent, setSent] = useState<Invitation>();
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(undefined);
    setSent(undefined);
    try {
      const r = await accountApi.createInvitation({ email, role: admin ? Role.OWNER : Role.MEMBER });
      setSent(r.invitation);
      setEmail("");
      setAdmin(false);
      onInvited(r.invitation?.email ?? email);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };
  return (
    <Card title={title}>
      <form className="form" onSubmit={submit}>
        <div className="row" style={{ alignItems: "flex-end", gap: 12 }}>
          <label className="field" style={{ flex: 1, minWidth: 240 }}>
            E-mail address
            <input type="email" value={email} onChange={(e) => setEmail(e.target.value)} required maxLength={320} />
          </label>
          <label className="check" style={{ paddingBottom: 8 }}>
            <input type="checkbox" checked={admin} onChange={(e) => setAdmin(e.target.checked)} />
            Admin
          </label>
          <button className="primary" disabled={busy || !email.trim()}>
            {busy ? "Adding…" : "Add"}
          </button>
        </div>
        <p className="muted small" style={{ margin: 0 }}>
          Admins add and remove people and change the team's settings. Members use everything else.
        </p>
        <ErrorNotice error={error} />
        {sent && (
          <div className="notice success">
            {sent.emailTime ? <>Invited {sent.email} and e-mailed them the link. </> : <>Invited {sent.email}. Send them this link. </>}
            They must sign in with <strong>{sent.email}</strong>; the link works for {days(sent)} days.
            <div className="secret">
              <code>{invitationLink(sent)}</code>
              <CopyButton text={invitationLink(sent)} />
            </div>
          </div>
        )}
      </form>
    </Card>
  );
}

function parseDomains(s: string): string[] {
  return s
    .split(/[\s,;]+/)
    .map((d) => d.trim().toLowerCase().replace(/^@/, ""))
    .filter(Boolean);
}

/** The team's join link: colleagues with an address at the allowed domains join as members. */
function JoinLinkCard() {
  const st = useAsync(() => accountApi.getJoinLink({}), []);
  const [error, setError] = useState("");
  const [domains, setDomains] = useState<string | null>(null);
  const set = async (enabled: boolean, keepAddress = false) => {
    setError("");
    try {
      await accountApi.setJoinLink({ enabled, keepAddress, domains: enabled && domains !== null ? parseDomains(domains) : [] });
      setDomains(null);
      st.reload();
    } catch (err) {
      setError(errorMessage(err));
    }
  };
  if (st.error) return <ErrorNotice error={st.error} />;
  if (!st.data) return null;
  const l = st.data.joinLink;
  const current = l ? l.domains.join(", ") : st.data.domain;
  const field = (
    <label className="field">
      Allowed e-mail domains
      <input type="text" value={domains ?? current} onChange={(e) => setDomains(e.target.value)} />
      <span className="muted small">Separate domains with commas. Public mail providers such as gmail.com can't be added.</span>
    </label>
  );
  return (
    <Card title="Join link">
      <div className="form">
        {l ? (
          <>
            <p className="muted" style={{ margin: 0 }}>
              Anyone who opens this link and signs in with an address at one of the allowed domains joins the team as a member.
            </p>
            <div className="secret">
              <code>{l.url}</code>
              <CopyButton text={l.url} />
            </div>
            {field}
            <div className="row">
              {domains !== null && domains !== current && (
                <button className="primary" onClick={() => set(true, true)}>
                  Save domains
                </button>
              )}
              <button onClick={() => confirm("Make a new join link? The current one stops working.") && set(true)}>New link</button>
              <button className="danger" onClick={() => confirm("Turn the join link off? It stops working.") && set(false)}>
                Turn off
              </button>
            </div>
          </>
        ) : st.data.unavailableReason ? (
          <p className="muted" style={{ margin: 0 }}>{st.data.unavailableReason}</p>
        ) : (
          <>
            <p className="muted" style={{ margin: 0 }}>
              One link for your colleagues: anyone who signs in through it with an address at one of the allowed domains joins
              the team as a member.
            </p>
            {field}
            <div className="row">
              <button onClick={() => set(true)}>Create a join link</button>
            </div>
          </>
        )}
        {error && <div className="notice error">{error}</div>}
      </div>
    </Card>
  );
}
