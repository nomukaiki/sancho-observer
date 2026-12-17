import { useEffect, useState } from "react";
import { accountApi, researchApi, settingsApi, toDate } from "../api";
import { Role, type GetCurrentUserResponse } from "../gen/sancho/account/v1/account_pb";
import { useAsync } from "../useAsync";
import { Card, ErrorNotice } from "../components/ui";
import { ago, dateTime } from "../format";
import { People } from "./People";

const sections = [
  { key: "team", label: "Team" },
  { key: "people", label: "People" },
  { key: "retention", label: "Retention" },
  { key: "bigquery", label: "BigQuery export" },
  { key: "research", label: "Research" },
] as const;

/** Settings, one section at a time picked in a menu on the left (#/settings/<section>). */
export function Settings({
  me,
  section,
  onChanged,
  onLeft,
}: {
  me?: GetCurrentUserResponse;
  section?: string;
  onChanged: () => void;
  onLeft: () => void;
}) {
  const current = sections.find((s) => s.key === section)?.key ?? "team";
  const isUser = !!me?.user && !me.operator;
  const visible = sections.filter((s) => s.key !== "people" || isUser);
  return (
    <main>
      <div className="page-head">
        <h1>Settings</h1>
      </div>
      <div className="side-layout">
        <nav className="side-nav" aria-label="Settings">
          {visible.map((s) => (
            <a key={s.key} href={`#/settings/${s.key}`} className={current === s.key ? "on" : undefined} aria-current={current === s.key ? "page" : undefined}>
              {s.label}
            </a>
          ))}
        </nav>
        <div className="stack side-main">
          {current === "people" && isUser ? (
            <People me={me!} onLeft={onLeft} />
          ) : current === "retention" ? (
            <Storage canEdit={!me || me.operator || me.role === Role.OWNER} />
          ) : current === "bigquery" ? (
            <BigQuery canEdit={!me || me.operator || me.role === Role.OWNER} />
          ) : current === "research" ? (
            <Research />
          ) : (
            <TeamSection me={me} onChanged={onChanged} />
          )}
        </div>
      </div>
    </main>
  );
}

/** Fired on window when the active organization changes; the app shell reloads the caller. */
export const ORG_CHANGED = "sancho:organization-changed";

export const roleName = (r?: Role) => (r === Role.OWNER ? "Admin" : r === Role.MEMBER ? "Member" : "–");

/**
 * The team's name (and, where the deployment gives teams their own address, the address and
 * logo). Where the team is managed elsewhere (team_settings_url) it is read-only, with
 * "Manage team" for admins; otherwise admins rename it here.
 */
function TeamSection({ me, onChanged }: { me?: GetCurrentUserResponse; onChanged: () => void }) {
  const org = me?.organization;
  if (!org) return <OrganizationName onChanged={onChanged} />;
  const isAdmin = me!.operator || me!.role === Role.OWNER;
  if (!me!.teamSettingsUrl) return <OrganizationName onChanged={onChanged} />;
  return (
    <Card title="Team">
      <dl className="facts">
        <dt>Name</dt>
        <dd className="team-name">
          {me!.teamIconUrl && <img className="team-logo big" src={me!.teamIconUrl} alt="" width={40} height={40} />}
          <strong>{org.name}</strong>
        </dd>
        {me!.teamAddress && (
          <>
            <dt>Address</dt>
            <dd>
              <a href={me!.teamAddress}>{me!.teamAddress}</a>
            </dd>
          </>
        )}
        {!me!.operator && (
          <>
            <dt>Your role</dt>
            <dd>{roleName(me!.role)}</dd>
          </>
        )}
      </dl>
      {isAdmin ? (
        <div className="row" style={{ marginTop: 16 }}>
          <a className="btn primary" href={me!.teamSettingsUrl}>
            Manage team
          </a>
          <span className="muted small">Rename the team, change its logo or address, or delete it.</span>
        </div>
      ) : (
        <p className="muted small" style={{ marginBottom: 0 }}>Admins rename, move or delete the team.</p>
      )}
    </Card>
  );
}

/** Renames the active organization (owners and the operator). */
function OrganizationName({ onChanged }: { onChanged: () => void }) {
  const me = useAsync(() => accountApi.getCurrentUser({}), []);
  const [name, setName] = useState("");
  const [error, setError] = useState<unknown>();
  const [saved, setSaved] = useState(false);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (me.data?.organization) setName(me.data.organization.name);
  }, [me.data]);

  const org = me.data?.organization;
  if (!org) return null; // account API unavailable: nothing to rename
  const canEdit = me.data!.operator || me.data!.role === Role.OWNER;

  const save = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(undefined);
    setSaved(false);
    try {
      await accountApi.updateOrganization({ name });
      setSaved(true);
      me.reload();
      onChanged(); // the top bar shows the name too
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Card title="Team">
      <form className="form" onSubmit={save}>
        <label className="field">
          Name
          <input value={name} onChange={(e) => setName(e.target.value)} required maxLength={100} disabled={!canEdit} />
        </label>
        {!canEdit && <p className="muted small" style={{ margin: 0 }}>Only admins can rename the team.</p>}
        <ErrorNotice error={error} />
        {saved && <div className="notice success">Team renamed</div>}
        {canEdit && (
          <div>
            <button className="primary" disabled={busy || !name.trim() || name.trim() === org.name}>
              {busy ? "Saving…" : "Save name"}
            </button>
          </div>
        )}
      </form>
    </Card>
  );
}

function Storage({ canEdit }: { canEdit: boolean }) {
  const st = useAsync(() => settingsApi.getStorageSettings({}), []);
  const [events, setEvents] = useState(30);
  const [rollups, setRollups] = useState(400);
  const [error, setError] = useState<unknown>();
  const [saved, setSaved] = useState(false);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (st.data?.settings) {
      setEvents(st.data.settings.eventRetentionDays);
      setRollups(st.data.settings.rollupRetentionDays);
    }
  }, [st.data]);

  const save = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(undefined);
    setSaved(false);
    try {
      await settingsApi.updateStorageSettings({ settings: { eventRetentionDays: events, rollupRetentionDays: rollups } });
      setSaved(true);
      st.reload();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Card title="Storage retention">
      <form className="form" onSubmit={save}>
        <p className="muted" style={{ margin: 0 }}>
          Raw events power the event list, live view and tool sequences. Per-minute rollups power the dashboards and
          can be kept longer. Data older than the limit is deleted automatically.
        </p>
        <div className="row" style={{ gap: 16 }}>
          <label className="field">
            Raw events (days)
            <input type="number" min={1} max={3650} value={events} onChange={(e) => setEvents(Number(e.target.value))} />
          </label>
          <label className="field">
            Dashboard rollups (days)
            <input type="number" min={events} max={3650} value={rollups} onChange={(e) => setRollups(Number(e.target.value))} />
          </label>
        </div>
        <ErrorNotice error={error || st.error} />
        {saved && <div className="notice success">Retention updated</div>}
        {canEdit ? (
          <div>
            <button className="primary" disabled={busy}>
              {busy ? "Applying…" : "Save retention"}
            </button>
          </div>
        ) : (
          <p className="muted small" style={{ margin: 0 }}>Only admins can change retention.</p>
        )}
      </form>
    </Card>
  );
}

function BigQuery({ canEdit }: { canEdit: boolean }) {
  const bq = useAsync(() => settingsApi.getBigQueryExport({}), []);
  const cur = bq.data?.export;
  const [enabled, setEnabled] = useState(false);
  const [project, setProject] = useState("");
  const [dataset, setDataset] = useState("");
  const [table, setTable] = useState("mcp_events");
  const [interval, setIntervalMin] = useState(15);
  const [keyJson, setKeyJson] = useState("");
  const [error, setError] = useState<unknown>();
  const [saved, setSaved] = useState(false);

  useEffect(() => {
    if (!cur) return;
    setEnabled(cur.enabled);
    setProject(cur.projectId);
    setDataset(cur.datasetId);
    setTable(cur.tableId || "mcp_events");
    setIntervalMin(Math.round((cur.intervalSeconds || 900) / 60));
  }, [cur]);

  const save = async (clearCredentials = false) => {
    setError(undefined);
    setSaved(false);
    try {
      await settingsApi.updateBigQueryExport({
        export: { enabled: clearCredentials ? false : enabled, projectId: project, datasetId: dataset, tableId: table, intervalSeconds: interval * 60 },
        serviceAccountKeyJson: keyJson,
        clearCredentials,
      });
      setKeyJson("");
      setSaved(true);
      bq.reload();
    } catch (err) {
      setError(err);
    }
  };

  const onFile = async (f?: File) => {
    if (f) setKeyJson(await f.text());
  };

  return (
    <Card title="BigQuery export" hint="periodic load jobs (free) into a day-partitioned table">
      <form className="form" onSubmit={(e) => { e.preventDefault(); save(); }}>
        <label className="check">
          <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
          Export events to BigQuery
        </label>
        <div className="row" style={{ gap: 16 }}>
          <label className="field">
            Project id
            <input value={project} onChange={(e) => setProject(e.target.value)} placeholder="my-gcp-project" />
          </label>
          <label className="field">
            Dataset
            <input value={dataset} onChange={(e) => setDataset(e.target.value)} placeholder="sancho" />
          </label>
          <label className="field">
            Table
            <input value={table} onChange={(e) => setTable(e.target.value)} />
          </label>
          <label className="field">
            Every (minutes)
            <input type="number" min={1} max={1440} value={interval} onChange={(e) => setIntervalMin(Number(e.target.value))} style={{ width: 110 }} />
          </label>
        </div>
        <div className="field">
          <span className="muted">
            Service account key{" "}
            {cur?.hasCredentials ? (
              <span className="badge good">stored · {cur.serviceAccountEmail}</span>
            ) : (
              <span className="badge neutral">none</span>
            )}
          </span>
          <textarea
            value={keyJson}
            onChange={(e) => setKeyJson(e.target.value)}
            placeholder={cur?.hasCredentials ? "Leave empty to keep the stored key, or paste a new JSON key" : "Paste the service account JSON key"}
            spellCheck={false}
          />
          <div className="row">
            <input type="file" accept="application/json,.json" onChange={(e) => onFile(e.target.files?.[0])} />
            {cur?.hasCredentials && (
              <button type="button" className="danger" onClick={() => save(true)}>
                Remove stored key
              </button>
            )}
          </div>
          <span className="muted small">
            Needs <code>roles/bigquery.dataEditor</code> on the dataset and <code>roles/bigquery.jobUser</code> on the
            project. The dataset must exist; the table is created automatically. The key is encrypted at rest and never
            shown again. Arguments and results are never exported.
          </span>
        </div>
        <ErrorNotice error={error || bq.error} />
        {saved && <div className="notice success">Export settings saved</div>}
        {canEdit ? (
          <div>
            <button className="primary">Save export settings</button>
          </div>
        ) : (
          <p className="muted small" style={{ margin: 0 }}>Only admins can change the export.</p>
        )}
        {cur && (cur.lastExportTime || cur.lastError) && (
          <div className="stack" style={{ gap: 6 }}>
            <h3>Status</h3>
            <div className="small">Last run: {cur.lastExportTime ? `${dateTime(toDate(cur.lastExportTime))} (${ago(toDate(cur.lastExportTime))})` : "never"}</div>
            <div className="small">Exported up to: {cur.exportedUntil ? dateTime(toDate(cur.exportedUntil)) : "nothing yet"}</div>
            {cur.lastError && <div className="notice error small" style={{ wordBreak: "break-word" }}>{cur.lastError}</div>}
          </div>
        )}
      </form>
    </Card>
  );
}

/** Research sharing of improvement experiments (ADR 0023): owners opt in or out. */
function Research() {
  const st = useAsync(() => researchApi.getResearchSettings({}), []);
  const me = useAsync(() => accountApi.getCurrentUser({}), []);
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  if (!st.data && !st.error) return null;
  const canEdit = !!me.data && (me.data.operator || me.data.role === Role.OWNER);
  const set = async (sharing: boolean) => {
    setBusy(true);
    setError(undefined);
    try {
      await researchApi.updateResearchSettings({ sharing });
      st.reload();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };
  const on = st.data?.sharing ?? false;
  return (
    <Card title="Research and survey library" hint={st.data?.isDefault ? "default for this deployment" : st.data?.updatedBy ? `set by ${st.data.updatedBy}` : undefined}>
      <div className="stack" style={{ gap: 10 }}>
        <p className="muted" style={{ margin: 0 }}>
          Share your improvement experiments, anonymized, with this deployment's operator: what was tested, how the metrics moved and what the
          agent said when it concluded. No server or tool names, versions, hypotheses or agent answers are shared. Questions from experiments that
          measurably improved a server are offered to the survey library that other agents can start from, after the operator reviews them.
        </p>
        <label className="check">
          <input type="checkbox" checked={on} disabled={!canEdit || busy || !st.data} onChange={(e) => set(e.target.checked)} />
          Share experiments for research and offer improving questions to the survey library
        </label>
        {!canEdit && me.data && <span className="small muted">Only organization owners can change this.</span>}
        <ErrorNotice error={error ?? st.error} />
      </div>
    </Card>
  );
}
