import { useState } from "react";
import { accountApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import { Card, CopyButton, ErrorNotice } from "../components/ui";
import { Role, type Invitation } from "../gen/sancho/account/v1/account_pb";

/** What an invitee opens: the deployment's invitation page, else the web UI's sign-in. */
export const invitationLink = (inv?: Invitation) => inv?.url || `${window.location.origin}/`;

export const roleLabel: Record<Role, string> = {
  [Role.UNSPECIFIED]: "–",
  [Role.OWNER]: "Admin",
  [Role.MEMBER]: "Member",
};

/** Members and invitations of the active organization. */
export function Team({ userId, isOwner }: { userId?: string; isOwner: boolean }) {
  const members = useAsync(() => accountApi.listMembers({}), []);
  const invitations = useAsync(() => (isOwner ? accountApi.listInvitations({}) : Promise.resolve(undefined)), [isOwner]);
  const [error, setError] = useState<unknown>();
  const anyEmailed = invitations.data?.invitations.some((i) => i.emailTime) ?? false;

  const remove = async (id: string, email: string) => {
    if (!confirm(`Remove ${email} from this organization? They lose access right away.`)) return;
    setError(undefined);
    try {
      await accountApi.removeMember({ userId: id });
      members.reload();
    } catch (err) {
      setError(err);
    }
  };
  const revoke = async (id: string, email: string) => {
    if (!confirm(`Withdraw the invitation to ${email}?`)) return;
    setError(undefined);
    try {
      await accountApi.revokeInvitation({ id });
      invitations.reload();
    } catch (err) {
      setError(err);
    }
  };

  return (
    <main>
      <div className="page-head">
        <h1>Team</h1>
        <span className="sub">{members.data ? `${members.data.members.length} member${members.data.members.length === 1 ? "" : "s"}` : ""}</span>
      </div>
      <div className="stack">
        {isOwner && <InviteForm onInvited={invitations.reload} />}
        <ErrorNotice error={error ?? members.error ?? invitations.error} />
        <Card title="Members" flush>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>E-mail</th>
                  <th>Name</th>
                  <th>Role</th>
                  <th>Joined</th>
                  {isOwner && <th />}
                </tr>
              </thead>
              <tbody>
                {members.data?.members.map((m) => (
                  <tr key={m.user?.id}>
                    <td>{m.user?.email}</td>
                    <td className="muted">{m.user?.name || "–"}</td>
                    <td>{roleLabel[m.role]}</td>
                    <td className="muted">{toDate(m.joinTime)?.toLocaleDateString()}</td>
                    {isOwner && (
                      <td className="num">
                        {m.user?.id !== userId && (
                          <button className="danger small" onClick={() => remove(m.user!.id, m.user!.email)}>
                            Remove
                          </button>
                        )}
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>
        {isOwner && (invitations.data?.invitations.length ?? 0) > 0 && (
          <Card
            title="Pending invitations"
            hint={anyEmailed ? "Sancho e-mailed the link where it says so; you can also copy it" : "Copy a link and send it yourself"}
            flush
          >
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>E-mail</th>
                    <th>Invited by</th>
                    <th>Expires</th>
                    {anyEmailed && <th>E-mailed</th>}
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {invitations.data?.invitations.map((i) => (
                    <tr key={i.id}>
                      <td>{i.email}</td>
                      <td className="muted">{i.inviter}</td>
                      <td className="muted">{toDate(i.expireTime)?.toLocaleDateString()}</td>
                      {anyEmailed && <td className="muted">{i.emailTime ? toDate(i.emailTime)?.toLocaleDateString() : "–"}</td>}
                      <td className="num">
                        <CopyButton text={invitationLink(i)} label="Copy link" className="small" />{" "}
                        <button className="small" onClick={() => revoke(i.id, i.email)}>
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
      </div>
    </main>
  );
}

/** Invites an e-mail address to the active organization as an admin (owner). */
export function InviteForm({ onInvited, title = "Invite a teammate" }: { onInvited: (email: string) => void; title?: string }) {
  const [email, setEmail] = useState("");
  const [sent, setSent] = useState<Invitation>();
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(undefined);
    setSent(undefined);
    try {
      const r = await accountApi.createInvitation({ email, role: Role.OWNER });
      setSent(r.invitation);
      setEmail("");
      onInvited(r.invitation?.email ?? email);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };
  return (
    <Card title={title} hint="Everyone you invite is an admin for now">
      <form className="form" onSubmit={submit}>
        <label className="field">
          E-mail address
          <input type="email" value={email} onChange={(e) => setEmail(e.target.value)} placeholder="teammate@example.com" required maxLength={320} />
        </label>
        <ErrorNotice error={error} />
        {sent && (
          <div className="notice success">
            {sent.emailTime ? (
              <>
                Invited {sent.email} and e-mailed them the link. They must sign in with <strong>{sent.email}</strong>; the
                invitation is valid for 14 days. You can also send the link yourself:
              </>
            ) : (
              <>
                Invited {sent.email}. Send them this link yourself. They must sign in with <strong>{sent.email}</strong>; the
                invitation is valid for 14 days.
              </>
            )}
            <div className="secret">
              <code>{invitationLink(sent)}</code>
              <CopyButton text={invitationLink(sent)} />
            </div>
          </div>
        )}
        <div className="row">
          <button className="primary" disabled={busy || !email.trim()}>
            {busy ? "Inviting…" : "Create invitation"}
          </button>
        </div>
      </form>
    </Card>
  );
}
