// The one place where an MCP server gets connected to Sancho. "Add MCP server" (Servers.tsx)
// shows these steps right after the server is named; the server's "Setup & tokens" tab shows
// the same steps for a server that already exists.

import { useEffect, useState } from "react";
import { serversApi, toDate } from "../api";
import { collectorEndpoint } from "../agentPrompt";
import { SDK_REPO, sdkInstallPrompt } from "../sdkPrompt";
import { CopyButton, ErrorNotice } from "../components/ui";
import { SdkTabs, useSdkLanguage } from "../components/SdkTabs";

export type StepState = "done" | "on" | "todo";

export function Step({ n, title, state, children }: { n: number; title: string; state: StepState; children?: React.ReactNode }) {
  return (
    <li className={state} aria-current={state === "on" ? "step" : undefined}>
      <span className="n" aria-hidden>
        {state === "done" ? "✓" : n}
      </span>
      <div className="body">
        <h4>{title}</h4>
        {children}
      </div>
    </li>
  );
}

/**
 * Steps from the token to the first event. `token` is a secret just created for the signed-in
 * person: it lives only in this component's props and is never logged or stored.
 */
export function ConnectSteps({
  server,
  first = 1,
  token,
  onCreateToken,
  onOpen,
}: {
  server?: { id: string; name: string };
  /** Number of the first step (the add card has "Name your server" before these). */
  first?: number;
  token?: string;
  /** Offered when no token was just created (the Setup tab of an existing server). */
  onCreateToken?: () => Promise<void>;
  onOpen?: (serverId: string) => void;
}) {
  const ready = server ? "on" : "todo";
  return (
    <>
      <Step n={first} title="Put the token in your server's environment" state={ready}>
        {token ? (
          <EnvFields key={token} token={token} />
        ) : onCreateToken ? (
          <CreateTokenButton onCreate={onCreateToken} />
        ) : (
          <p className="muted small" style={{ margin: 0 }}>
            The token appears here after step 1.
          </p>
        )}
      </Step>
      <Step n={first + 1} title="Add the Sancho SDK to your server" state={ready}>
        {server && <SdkStep server={server} />}
      </Step>
      <Step n={first + 2} title="Restart your server and use one of its tools" state={ready}>
        {server && <FirstEvent serverId={server.id} name={server.name} onOpen={onOpen} />}
      </Step>
    </>
  );
}

function CreateTokenButton({ onCreate }: { onCreate: () => Promise<void> }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  return (
    <div className="stack" style={{ gap: 8 }}>
      <div className="row" style={{ gap: 12 }}>
        <button
          className="primary"
          disabled={busy}
          onClick={async () => {
            setBusy(true);
            setError(undefined);
            try {
              await onCreate();
            } catch (err) {
              setError(err);
            } finally {
              setBusy(false);
            }
          }}
        >
          {busy ? "Creating…" : "Create token"}
        </button>
        <span className="muted small">Already set on the server? Skip this step. Existing tokens keep working.</span>
      </div>
      <ErrorNotice error={error} />
    </div>
  );
}

/** Hides the secret part of a token; the prefix stays so it can be matched to the token table. */
function maskToken(token: string): string {
  const prefix = /^sancho_[^_]+_/.exec(token)?.[0] ?? "";
  return prefix + "•".repeat(24);
}

/**
 * The two variables the SDK reads, each with its own copy button. The token is masked until the
 * person chooses to view it, so it isn't exposed on a shared screen; copying works either way.
 */
export function EnvFields({ token }: { token: string }) {
  const endpoint = collectorEndpoint();
  const [shown, setShown] = useState(false);
  return (
    <div className="stack" style={{ gap: 10 }}>
      <div className="notice warn small">
        Copy the token now: you can't get it again after you leave this page, and Sancho keeps only a hash of it. If you
        lose it, create another one in the server's Setup &amp; tokens tab.
      </div>
      <div className="env-field">
        <code className="key">SANCHO_TOKEN</code>
        <code className={shown ? "val" : "val masked"}>{shown ? token : maskToken(token)}</code>
        <div className="actions">
          <button type="button" aria-label={shown ? "Hide token" : "View token"} onClick={() => setShown((v) => !v)}>
            {shown ? "Hide" : "View"}
          </button>
          <CopyButton text={token} />
        </div>
      </div>
      <div className="env-field">
        <code className="key">SANCHO_ENDPOINT</code>
        <code className="val">{endpoint}</code>
        <CopyButton text={endpoint} />
      </div>
      <div className="row muted small" style={{ gap: 12, alignItems: "flex-start" }}>
        <CopyButton className="small" label="Copy both as .env lines" text={`SANCHO_TOKEN=${token}\nSANCHO_ENDPOINT=${endpoint}\n`} />
        <span style={{ flex: "1 1 280px" }}>
          Set them wherever your server reads its environment: a git-ignored <code>.env</code>, your host's secret store, or
          the <code>env</code> block of the MCP client config that starts it. Never commit the token.
        </span>
      </div>
    </div>
  );
}

function SdkStep({ server }: { server: { id: string; name: string } }) {
  const [sdk, choose] = useSdkLanguage();
  const [mode, setMode] = useState<"agent" | "manual">("agent");
  const prompt = sdkInstallPrompt(server);
  return (
    <div className="stack" style={{ gap: 10 }}>
      <div className="segmented" role="tablist" aria-label="How to add the SDK" style={{ alignSelf: "flex-start" }}>
        <button type="button" role="tab" aria-selected={mode === "agent"} className={mode === "agent" ? "on" : ""} onClick={() => setMode("agent")}>
          With your coding agent
        </button>
        <button type="button" role="tab" aria-selected={mode === "manual"} className={mode === "manual" ? "on" : ""} onClick={() => setMode("manual")}>
          By hand
        </button>
      </div>
      {mode === "agent" ? (
        <>
          <div className="row" style={{ gap: 12, justifyContent: "space-between", flexWrap: "nowrap", alignItems: "flex-start" }}>
            <span className="muted small">
              Paste this prompt into Claude Code, Cursor or any coding agent. It finds your server's language (TypeScript,
              Python, Go, Rust or .NET) and adds the SDK. The token stays with you.
            </span>
            <CopyButton className="primary" label="Copy prompt" text={prompt} />
          </div>
          <pre className="block prompt-preview">{prompt}</pre>
        </>
      ) : (
        <>
          <SdkTabs sdk={sdk} onChoose={choose} />
          <div className="secret">
            <code>{sdk.install}</code>
            <CopyButton text={sdk.install} />
          </div>
          <pre className="block" style={{ whiteSpace: "pre-wrap", margin: 0 }}>
            {sdk.example}
          </pre>
          <p className="muted small" style={{ margin: 0 }}>
            {sdk.instrument} Needs {sdk.requires}.{" "}
            <a href={`${SDK_REPO}/tree/main/sdk/${sdk.id}`} target="_blank" rel="noreferrer">
              SDK docs
            </a>
          </p>
        </>
      )}
    </div>
  );
}

/** Polls the server until its first event arrives. */
function FirstEvent({ serverId, name, onOpen }: { serverId: string; name: string; onOpen?: (id: string) => void }) {
  const [last, setLast] = useState<Date | undefined>();
  useEffect(() => {
    if (last) return;
    let stop = false;
    const check = async () => {
      try {
        const r = await serversApi.getServer({ id: serverId });
        if (!stop && r.server?.lastEventTime) setLast(toDate(r.server.lastEventTime));
      } catch {
        // keep waiting; the page shows its own errors
      }
    };
    check();
    const id = setInterval(check, 3000);
    return () => {
      stop = true;
      clearInterval(id);
    };
  }, [serverId, last]);
  return (
    <div className="row" style={{ justifyContent: "space-between", flexWrap: "wrap" }}>
      {last ? (
        <span className="first-event ok">
          <span className="live-dot" /> {name} is sending events.
        </span>
      ) : (
        <span className="first-event muted">
          <span className="wait-dot" /> Waiting for the first event from {name}…
        </span>
      )}
      {onOpen && (
        <button className={last ? "primary" : ""} onClick={() => onOpen(serverId)}>
          Open dashboard
        </button>
      )}
    </div>
  );
}
