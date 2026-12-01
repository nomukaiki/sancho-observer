import { useState } from "react";
import { accountApi, setActiveOrg } from "../api";
import { Card, ErrorNotice } from "../components/ui";
import type { GetCurrentUserResponse, Invitation } from "../gen/sancho/account/v1/account_pb";
import type { CreateServerResponse } from "../gen/sancho/monitor/v1/servers_pb";
import { AddServer, TokenReveal } from "./Servers";
import { InviteForm } from "./Team";

type Step = "organization" | "server" | "team";

/**
 * First run for a signed-in user who belongs to no organization: join one they were invited
 * to, or (where the deployment allows it) create one, add a first MCP server and invite
 * teammates.
 */
export function Onboarding({ me, onDone }: { me: GetCurrentUserResponse; onDone: (path?: string) => void }) {
  const [step, setStep] = useState<Step>("organization");
  const [orgName, setOrgName] = useState("");
  const [created, setCreated] = useState<CreateServerResponse | null>(null);
  const [invited, setInvited] = useState<string[]>([]);

  // Deployments with a single organization: people join it by invitation only.
  if (!me.canCreateOrganization) {
    return (
      <main style={{ maxWidth: 640, paddingTop: 48 }}>
        <div className="stack">
          <h1>Welcome to Sancho{me.user?.name ? `, ${me.user.name.split(" ")[0]}` : ""}</h1>
          {me.invitations.length > 0 ? (
            <Invitations invitations={me.invitations} onJoined={() => onDone()} />
          ) : (
            <Card>
              <p style={{ margin: 0 }}>
                You are not a member of this Sancho yet. Ask an admin to invite <strong>{me.user?.email}</strong>, then
                reload this page.
              </p>
            </Card>
          )}
        </div>
      </main>
    );
  }

  return (
    <main style={{ maxWidth: 640, paddingTop: 48 }}>
      <div className="stack">
        <div>
          <h1>Welcome to Sancho{me.user?.name ? `, ${me.user.name.split(" ")[0]}` : ""}</h1>
          <p className="muted" style={{ marginBottom: 0 }}>
            {step === "organization" && "Set up your organization. Your MCP servers, dashboards and teammates live in it."}
            {step === "server" && `${orgName} is ready. Register an MCP server to get its ingest token.`}
            {step === "team" && "Invite the people you work with. You can do this later from the Team page."}
          </p>
        </div>
        <Steps step={step} />

        {step === "organization" && (
          <>
            {me.invitations.length > 0 && <Invitations invitations={me.invitations} onJoined={() => onDone()} />}
            <CreateOrganization
              suggested={me.invitations.length > 0}
              onCreated={(id, name) => {
                setActiveOrg(id);
                setOrgName(name);
                setStep("server");
              }}
            />
          </>
        )}

        {step === "server" &&
          (created ? (
            <>
              <TokenReveal created={created} onClose={() => setStep("team")} onOpen={(id) => onDone(`/servers/${id}/overview`)} />
              <div className="row">
                <button className="primary" onClick={() => setStep("team")}>
                  Next: invite your team
                </button>
              </div>
            </>
          ) : (
            <>
              <AddServer onCreated={setCreated} onCancel={() => setStep("team")} />
              <div className="row">
                <button className="link" onClick={() => setStep("team")}>
                  Skip for now
                </button>
              </div>
            </>
          ))}

        {step === "team" && (
          <>
            <InviteForm title="Invite your team" onInvited={(email) => setInvited((l) => [...l, email])} />
            {invited.length > 0 && <p className="muted small">Invited: {invited.join(", ")}</p>}
            <div className="row">
              <button className="primary" onClick={() => onDone()}>
                {invited.length > 0 ? "Go to Sancho" : "Skip and go to Sancho"}
              </button>
            </div>
          </>
        )}
      </div>
    </main>
  );
}

function Steps({ step }: { step: Step }) {
  const steps: [Step, string][] = [
    ["organization", "Organization"],
    ["server", "MCP server"],
    ["team", "Team"],
  ];
  const at = steps.findIndex(([s]) => s === step);
  return (
    <ol className="steps" aria-label="Setup steps">
      {steps.map(([s, label], i) => (
        <li key={s} className={i === at ? "on" : i < at ? "done" : undefined} aria-current={i === at ? "step" : undefined}>
          <span className="n">{i + 1}</span>
          {label}
        </li>
      ))}
    </ol>
  );
}

function Invitations({ invitations, onJoined }: { invitations: Invitation[]; onJoined: () => void }) {
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState("");
  const join = async (inv: Invitation) => {
    setBusy(inv.id);
    setError(undefined);
    try {
      const r = await accountApi.acceptInvitation({ id: inv.id });
      setActiveOrg(r.organization?.id ?? "");
      onJoined();
    } catch (err) {
      setError(err);
      setBusy("");
    }
  };
  return (
    <Card title="You have been invited">
      <div className="stack">
        {invitations.map((inv) => (
          <div className="row" key={inv.id} style={{ justifyContent: "space-between" }}>
            <div>
              <strong>{inv.organization?.name}</strong>
              <div className="muted small">Invited by {inv.inviter}</div>
            </div>
            <button className="primary" disabled={!!busy} onClick={() => join(inv)}>
              {busy === inv.id ? "Joining…" : "Join"}
            </button>
          </div>
        ))}
        <ErrorNotice error={error} />
      </div>
    </Card>
  );
}

function CreateOrganization({ suggested, onCreated }: { suggested: boolean; onCreated: (id: string, name: string) => void }) {
  const [name, setName] = useState("");
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(undefined);
    try {
      const r = await accountApi.createOrganization({ name });
      onCreated(r.organization!.id, r.organization!.name);
    } catch (err) {
      setError(err);
      setBusy(false);
    }
  };
  return (
    <Card title={suggested ? "Or create your own organization" : "Name your organization"}>
      <form className="form" onSubmit={submit}>
        <label className="field">
          Organization name
          <input value={name} onChange={(e) => setName(e.target.value)} placeholder="Acme Inc." required maxLength={100} autoFocus={!suggested} />
        </label>
        <p className="muted small" style={{ margin: 0 }}>
          Usually your company or team name.
        </p>
        <ErrorNotice error={error} />
        <div className="row">
          <button className="primary" disabled={busy || !name.trim()}>
            {busy ? "Creating…" : "Create organization"}
          </button>
        </div>
      </form>
    </Card>
  );
}
