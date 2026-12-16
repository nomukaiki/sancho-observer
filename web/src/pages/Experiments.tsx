import { useEffect, useState } from "react";
import { experimentsApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import {
  AgentExperimentAccess,
  Agreement,
  ExperimentMetric,
  ExperimentOutcome,
  ExperimentStatus,
  MetricCall,
  type Experiment,
  type MetricRef,
  type MetricResult,
} from "../gen/sancho/monitor/v1/experiments_pb";
import { AnswerType } from "../gen/sancho/companion/v1/companion_pb";
import { Card, CopyButton, ErrorNotice } from "../components/ui";
import { ago, dateTime, num, pct } from "../format";

// Improvement experiments (ADR 0023): agents (or people) test one change to the MCP server
// against the metric they care about; this tab shows them, starts drafts and concludes them.

const metricLabel: Record<number, string> = {
  [ExperimentMetric.USEFUL_SHARE]: "Useful (agents' answers)",
  [ExperimentMetric.WRONG_TOOL_SHARE]: "Wrong tool (agents' answers)",
  [ExperimentMetric.DATA_FIT_RIGHT_SHARE]: "Data fit right",
  [ExperimentMetric.TASK_COMPLETE_SHARE]: "Task complete",
  [ExperimentMetric.ANSWER_SHARE]: "Answer share",
  [ExperimentMetric.ERROR_RATE]: "Error rate",
  [ExperimentMetric.INVALID_PARAMS_RATE]: "Invalid params rate",
  [ExperimentMetric.RETRY_RATE]: "Retry rate",
  [ExperimentMetric.P95_LATENCY]: "p95 latency",
};

function metricName(m?: MetricRef): string {
  if (!m) return "–";
  if (m.metric === ExperimentMetric.ANSWER_SHARE) return `“${m.questionKey}” = ${m.choice}`;
  return metricLabel[m.metric] ?? "–";
}

const statusInfo: Record<number, { label: string; tone: string }> = {
  [ExperimentStatus.DRAFT]: { label: "draft", tone: "neutral" },
  [ExperimentStatus.RUNNING]: { label: "running", tone: "warning" },
  [ExperimentStatus.CONCLUDED]: { label: "concluded", tone: "good" },
  [ExperimentStatus.ABANDONED]: { label: "abandoned", tone: "neutral" },
};

const outcomeInfo: Record<number, { label: string; tone: string }> = {
  [ExperimentOutcome.IMPROVED]: { label: "improved", tone: "good" },
  [ExperimentOutcome.NO_CHANGE]: { label: "no change", tone: "neutral" },
  [ExperimentOutcome.REGRESSED]: { label: "regressed", tone: "critical" },
  [ExperimentOutcome.INCONCLUSIVE]: { label: "inconclusive", tone: "neutral" },
};

const callInfo: Record<number, { label: string; tone: string }> = {
  [MetricCall.BETTER]: { label: "better", tone: "good" },
  [MetricCall.WORSE]: { label: "worse", tone: "critical" },
  [MetricCall.NO_DIFFERENCE]: { label: "no difference", tone: "neutral" },
  [MetricCall.NOT_ENOUGH_DATA]: { label: "not enough data", tone: "neutral" },
};

const agreementLabel: Record<number, string> = { [Agreement.YES]: "yes", [Agreement.PARTLY]: "partly", [Agreement.NO]: "no" };

function Badge({ info }: { info?: { label: string; tone: string } }) {
  if (!info) return null;
  return <span className={`badge ${info.tone}`}>{info.label}</span>;
}

function value(m: MetricResult, v: number): string {
  return m.unit === "ms" ? `${v.toFixed(0)} ms` : pct(v);
}

function diff(m: MetricResult): string {
  if (m.call === MetricCall.NOT_ENOUGH_DATA || m.call === MetricCall.UNSPECIFIED) return "–";
  const sign = (v: number) => (v > 0 ? "+" : "");
  if (m.unit === "ms") return `${sign(m.difference)}${m.difference.toFixed(0)} ms`;
  const p = (v: number) => `${sign(v)}${(v * 100).toFixed(1)} pts`;
  return `${p(m.difference)} [${(m.differenceLow * 100).toFixed(1)}, ${(m.differenceHigh * 100).toFixed(1)}]`;
}

function MetricsTable({ metrics }: { metrics: MetricResult[] }) {
  return (
    <div className="table-wrap">
      <table>
        <thead>
          <tr>
            <th>Metric</th>
            <th>Role</th>
            <th className="num">Baseline</th>
            <th className="num">Candidate</th>
            <th className="num">Difference [95%]</th>
            <th>Call</th>
          </tr>
        </thead>
        <tbody>
          {metrics.map((m, i) => (
            <tr key={i}>
              <td>
                {metricName(m.metric)}
                <span className="muted small"> {m.higherIsBetter ? "↑ better" : "↓ better"}</span>
              </td>
              <td className="small">{m.role}</td>
              <td className="num">
                {value(m, m.baseline)} <span className="muted small">n={num(m.baselineN)}</span>
              </td>
              <td className="num">
                {m.candidateN ? value(m, m.candidate) : "–"} <span className="muted small">n={num(m.candidateN)}</span>
              </td>
              <td className="num mono">{diff(m)}</td>
              <td>
                <Badge info={callInfo[m.call]} />
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function AccessSetting({ serverId }: { serverId: string }) {
  const st = useAsync(() => experimentsApi.getExperimentSettings({ serverId }), [serverId]);
  const [error, setError] = useState<unknown>();
  const access = st.data?.agentAccess ?? AgentExperimentAccess.DRAFT_ONLY;
  const set = async (a: AgentExperimentAccess) => {
    setError(undefined);
    try {
      await experimentsApi.updateExperimentSettings({ serverId, agentAccess: a });
      st.reload();
    } catch (err) {
      setError(err);
    }
  };
  const options: [AgentExperimentAccess, string][] = [
    [AgentExperimentAccess.OFF, "Off"],
    [AgentExperimentAccess.DRAFT_ONLY, "Agents plan, you start"],
    [AgentExperimentAccess.ON, "Agents plan and start"],
  ];
  return (
    <div className="stack" style={{ gap: 6 }}>
      <div className="row">
        <span className="small muted">Coding agents (Sancho MCP server, CLI):</span>
        <div className="segmented" role="group" aria-label="Agent access to experiments">
          {options.map(([a, label]) => (
            <button key={a} type="button" className={access === a ? "on" : undefined} onClick={() => set(a)} disabled={!st.data}>
              {label}
            </button>
          ))}
        </div>
      </div>
      <ErrorNotice error={error ?? st.error} />
    </div>
  );
}

function StartForm({ e, onDone }: { e: Experiment; onDone: () => void }) {
  const [summary, setSummary] = useState("");
  const [candidate, setCandidate] = useState("");
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const start = async (ev: React.FormEvent) => {
    ev.preventDefault();
    setBusy(true);
    setError(undefined);
    try {
      await experimentsApi.startExperiment({ serverId: e.serverId, experimentId: e.id, changeSummary: summary, candidateVersion: candidate });
      onDone();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };
  return (
    <form className="stack" style={{ gap: 10 }} onSubmit={start}>
      <p className="small muted" style={{ margin: 0 }}>
        Starting adds the experiment's survey campaign to the agent companion settings. It asks every version, so start before the change is
        released: version {e.baselineVersion} is then asked the same questions.
      </p>
      <div className="grid cols-2">
        <label className="field">
          What changes
          <input value={summary} maxLength={1000} onChange={(x) => setSummary(x.target.value)} placeholder="e.g. platform field in results" />
        </label>
        <label className="field">
          Version with the change (optional)
          <input value={candidate} maxLength={128} onChange={(x) => setCandidate(x.target.value)} placeholder="first new version seen" />
        </label>
      </div>
      <ErrorNotice error={error} />
      <div className="row">
        <button className="primary" disabled={busy}>
          {busy ? "Starting…" : "Start experiment"}
        </button>
      </div>
    </form>
  );
}

function ConcludeForm({ e, suggested, onDone }: { e: Experiment; suggested: ExperimentOutcome; onDone: () => void }) {
  const [outcome, setOutcome] = useState<ExperimentOutcome>(suggested || ExperimentOutcome.INCONCLUSIVE);
  const [note, setNote] = useState("");
  const [objective, setObjective] = useState<Agreement>(Agreement.UNSPECIFIED);
  const [helped, setHelped] = useState<Agreement>(Agreement.UNSPECIFIED);
  const [comment, setComment] = useState("");
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    if (suggested) setOutcome(suggested);
  }, [suggested]);
  const conclude = async (ev: React.FormEvent) => {
    ev.preventDefault();
    setBusy(true);
    setError(undefined);
    try {
      await experimentsApi.concludeExperiment({
        serverId: e.serverId, experimentId: e.id, outcome, note,
        selfAssessment: { objectiveMet: objective, sanchoHelped: helped, comment },
      });
      onDone();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };
  const agree = (v: Agreement, set: (a: Agreement) => void, label: string) => (
    <div className="segmented" role="group" aria-label={label}>
      {[Agreement.YES, Agreement.PARTLY, Agreement.NO].map((a) => (
        <button key={a} type="button" className={v === a ? "on" : undefined} onClick={() => set(a)}>
          {agreementLabel[a]}
        </button>
      ))}
    </div>
  );
  return (
    <form className="stack" style={{ gap: 10 }} onSubmit={conclude}>
      <div className="grid cols-2">
        <label className="field">
          Outcome
          <select value={outcome} onChange={(x) => setOutcome(Number(x.target.value))}>
            {[ExperimentOutcome.IMPROVED, ExperimentOutcome.NO_CHANGE, ExperimentOutcome.REGRESSED, ExperimentOutcome.INCONCLUSIVE].map((o) => (
              <option key={o} value={o}>
                {outcomeInfo[o].label}
                {o === suggested ? " (measured)" : ""}
              </option>
            ))}
          </select>
        </label>
        <label className="field">
          What was learned
          <input value={note} maxLength={1000} onChange={(x) => setNote(x.target.value)} placeholder="shown in later improvement briefs" />
        </label>
      </div>
      <div className="card" style={{ background: "var(--surface-2)" }}>
        <div className="small" style={{ fontWeight: 600, marginBottom: 8 }}>Sancho asks you back</div>
        <div className="stack" style={{ gap: 8 }}>
          <div className="row">
            <span className="small" style={{ minWidth: 260 }}>Did the change reach the objective in the hypothesis?</span>
            {agree(objective, setObjective, "Objective met")}
          </div>
          <div className="row">
            <span className="small" style={{ minWidth: 260 }}>Did Sancho's data and questions help you decide?</span>
            {agree(helped, setHelped, "Sancho helped")}
          </div>
          <label className="field">
            What would have helped more? (optional)
            <input value={comment} maxLength={500} onChange={(x) => setComment(x.target.value)} />
          </label>
        </div>
      </div>
      <ErrorNotice error={error} />
      <div className="row">
        <button className="primary" disabled={busy || !objective || !helped}>
          {busy ? "Concluding…" : "Conclude experiment"}
        </button>
      </div>
    </form>
  );
}

function Detail({ e, onChanged }: { e: Experiment; onChanged: () => void }) {
  const res = useAsync(() => experimentsApi.getExperiment({ serverId: e.serverId, experimentId: e.id }), [e.id, e.status]);
  const r = res.data?.result;
  const [error, setError] = useState<unknown>();
  const abandon = async () => {
    setError(undefined);
    try {
      await experimentsApi.concludeExperiment({ serverId: e.serverId, experimentId: e.id, abandon: true });
      onChanged();
    } catch (err) {
      setError(err);
    }
  };
  const sa = e.selfAssessment;
  return (
    <div className="stack" style={{ gap: 14 }}>
      <table className="kv small">
        <tbody>
          <tr><th>Hypothesis</th><td>{e.spec?.hypothesis}</td></tr>
          {e.changeSummary && <tr><th>Change</th><td>{e.changeSummary}</td></tr>}
          <tr><th>Tools</th><td className="mono">{e.spec?.tools.join(", ")}</td></tr>
          <tr><th>Primary metric</th><td>{metricName(e.spec?.primary)}</td></tr>
          <tr>
            <th>Versions</th>
            <td className="mono">
              {e.baselineVersion} → {r?.candidateVersion || e.candidateVersion || <span className="muted">first new version</span>}
            </td>
          </tr>
          <tr>
            <th>Planned</th>
            <td>
              {dateTime(toDate(e.createTime))} by {e.createdBy}
              {e.createdByAgent && <span className="badge neutral" style={{ marginLeft: 6 }}>agent</span>}
            </td>
          </tr>
          {e.startTime && <tr><th>Running</th><td>{dateTime(toDate(e.startTime))} – {dateTime(toDate(e.endTime))}</td></tr>}
          {r && <tr><th>Campaign answers</th><td>{num(r.campaignAnswers)}</td></tr>}
        </tbody>
      </table>

      {(e.spec?.questions.length ?? 0) > 0 && (
        <div>
          <div className="small muted" style={{ marginBottom: 4 }}>Questions agents are asked</div>
          <ul style={{ margin: 0, paddingLeft: 18 }}>
            {e.spec!.questions.map((q) => (
              <li key={q.key}>
                {q.text}{" "}
                <span className="muted small">
                  ({q.type === AnswerType.YES_NO ? "yes / no" : q.type === AnswerType.CHOICE ? q.choices.join(" / ") : "short text"} · <span className="mono">{q.key}</span>)
                </span>
              </li>
            ))}
          </ul>
        </div>
      )}

      <ErrorNotice error={res.error ?? error} />
      {r && (
        <>
          <div className="row">
            <strong>Result:</strong>
            {r.ready ? <Badge info={outcomeInfo[r.verdict]} /> : <span className="badge neutral">collecting data</span>}
            {!r.ready && r.checkAgainTime && <span className="small muted">check again around {dateTime(toDate(r.checkAgainTime))}</span>}
          </div>
          <MetricsTable metrics={r.metrics} />
          {r.warnings.length > 0 && (
            <div className="notice warn small">
              <ul style={{ margin: 0, paddingLeft: 18 }}>
                {r.warnings.map((w) => (
                  <li key={w}>{w}</li>
                ))}
              </ul>
            </div>
          )}
        </>
      )}

      {e.status === ExperimentStatus.CONCLUDED && (
        <div className="stack" style={{ gap: 6 }}>
          <div className="row">
            <strong>Concluded:</strong> <Badge info={outcomeInfo[e.outcome]} />
            <span className="small muted">measured</span> <Badge info={outcomeInfo[e.measuredVerdict]} />
          </div>
          {e.conclusionNote && <div className="small">Learned: {e.conclusionNote}</div>}
          {sa && (
            <div className="small">
              Objective met: <strong>{agreementLabel[sa.objectiveMet]}</strong> · Sancho helped: <strong>{agreementLabel[sa.sanchoHelped]}</strong>
              {sa.comment && <span className="muted"> · “{sa.comment}”</span>}
            </div>
          )}
          {e.claimMismatch && <div className="notice warn small">The conclusion disagrees with what Sancho measured.</div>}
        </div>
      )}

      {e.status === ExperimentStatus.DRAFT && <StartForm e={e} onDone={onChanged} />}
      {e.status === ExperimentStatus.RUNNING && <ConcludeForm e={e} suggested={r?.ready ? r.verdict : ExperimentOutcome.UNSPECIFIED} onDone={onChanged} />}
      {(e.status === ExperimentStatus.DRAFT || e.status === ExperimentStatus.RUNNING) && (
        <div>
          <button type="button" onClick={abandon}>
            Abandon
          </button>
        </div>
      )}
    </div>
  );
}

export function Experiments({ serverId }: { serverId: string }) {
  const list = useAsync(() => experimentsApi.listExperiments({ serverId, limit: 50 }), [serverId]);
  const [open, setOpen] = useState<string>();
  const items = list.data?.experiments ?? [];
  useEffect(() => {
    if (!open && items.length > 0) setOpen(items[0].id);
  }, [items, open]);

  return (
    <div className="stack">
      <Card title="Improvement experiments" hint="test one change at a time against what agents care about">
        <div className="stack" style={{ gap: 12 }}>
          <p className="small muted" style={{ margin: 0 }}>
            A coding agent connected to the Sancho MCP server plans an experiment: a hypothesis, the metric that should move and up to three questions
            of its own for agents. Sancho asks agents those questions on both versions, compares the version before the change with the one after
            it, and checks that errors, invalid calls and latency did not get worse. When it concludes, Sancho asks the agent whether it reached its
            objective and compares the answer with the data.
          </p>
          <AccessSetting serverId={serverId} />
          <div className="row small">
            <span className="muted">Start in your coding agent with the</span> <code>run_improvement_loop</code> <span className="muted">prompt, or paste:</span>
            <CopyButton text="Use the Sancho MCP server's run_improvement_loop prompt to improve this MCP server, one tested change at a time." label="Copy instruction" />
          </div>
        </div>
      </Card>
      <ErrorNotice error={list.error} />
      {list.data && items.length === 0 && (
        <Card>
          <div className="empty">No experiments yet. Agents plan them with plan_experiment; drafts appear here for you to start.</div>
        </Card>
      )}
      {items.map((e) => (
        <Card
          key={e.id}
          title={e.spec?.title ?? e.id}
          hint={
            <span className="row" style={{ gap: 6 }}>
              <Badge info={statusInfo[e.status]} />
              {e.status === ExperimentStatus.CONCLUDED && <Badge info={outcomeInfo[e.outcome]} />}
              {e.claimMismatch && <span className="badge warning">claim ≠ data</span>}
              <span className="muted">{ago(toDate(e.createTime))}</span>
            </span>
          }
        >
          {open === e.id ? (
            <Detail e={e} onChanged={list.reload} />
          ) : (
            <div className="row">
              <span className="small muted" style={{ flex: 1 }}>{e.spec?.hypothesis}</span>
              <button type="button" onClick={() => setOpen(e.id)}>
                Details
              </button>
            </div>
          )}
        </Card>
      ))}
      <p className="small muted">Hypotheses, questions and notes are written by agents through the API; read them as you would any user-facing copy.</p>
    </div>
  );
}
