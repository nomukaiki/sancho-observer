import { useMemo, useState } from "react";
import { fromDate, signalsApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import type { AgentFeedbackRow, ChoiceCount, CountedText } from "../gen/sancho/monitor/v1/signals_pb";
import { Card, CopyButton, ErrorNotice, StatTile } from "../components/ui";
import { RangePicker } from "../filters";
import { dateTime, num, pct } from "../format";

// What agents said about the server's tools when the agent companion asked them (ADR 0016).

const outcomeParts = [
  { key: "useful", label: "useful", color: "var(--good-ink)" },
  { key: "partlyUseful", label: "partly", color: "var(--warning-ink)" },
  { key: "notUseful", label: "not useful", color: "var(--critical-ink)" },
  { key: "wrongTool", label: "wrong tool", color: "var(--text-muted)" },
] as const;

const fitLabel: Record<string, string> = { right: "right", too_much: "too much", too_little: "too little", wrong_shape: "wrong shape" };

function OutcomeBar({ row }: { row: AgentFeedbackRow }) {
  const total = outcomeParts.reduce((n, p) => n + Number(row[p.key]), 0);
  if (!total) return <span className="muted small">no verdicts</span>;
  return (
    <div>
      <div style={{ display: "flex", height: 10, borderRadius: 5, overflow: "hidden", background: "var(--surface-2)" }} aria-hidden>
        {outcomeParts.map((p) => (
          <div key={p.key} style={{ width: `${(100 * Number(row[p.key])) / total}%`, background: p.color }} />
        ))}
      </div>
      <div className="small muted" style={{ marginTop: 4 }}>
        {outcomeParts.map((p) => `${pct(Number(row[p.key]) / total)} ${p.label}`).join(" · ")}
      </div>
    </div>
  );
}

function Choices({ list, labels }: { list: ChoiceCount[]; labels?: Record<string, string> }) {
  const total = list.reduce((n, c) => n + Number(c.count), 0);
  if (!total) return <span className="muted">–</span>;
  return <span>{list.map((c) => `${labels?.[c.choice] ?? c.choice} ${pct(Number(c.count) / total)}`).join(" · ")}</span>;
}

function Texts({ list }: { list: CountedText[] }) {
  if (list.length === 0) return <span className="muted">–</span>;
  return (
    <ul style={{ margin: 0, paddingLeft: 18 }}>
      {list.map((t) => (
        <li key={t.text}>
          {t.text} {Number(t.count) > 1 && <span className="muted small">×{num(t.count)}</span>}
        </li>
      ))}
    </ul>
  );
}

/** Loads the improvement brief on demand and offers it for copying. */
function PromptBox({ serverId, range, version, tool }: { serverId: string; range: { start: ReturnType<typeof fromDate>; end: ReturnType<typeof fromDate> }; version: string; tool?: string }) {
  const [text, setText] = useState("");
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const load = async () => {
    setBusy(true);
    setError(undefined);
    try {
      const res = await signalsApi.getImprovementBrief({ serverId, range, serverVersion: version, tool: tool ?? "" });
      setText(res.markdown);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="stack" style={{ gap: 8 }}>
      <div className="row">
        <button type="button" className={tool ? undefined : "primary"} onClick={load} disabled={busy}>
          {busy ? "Building…" : text ? "Rebuild prompt" : tool ? "Prompt for this tool" : "Build prompt for your coding agent"}
        </button>
        {text && <CopyButton text={text} label="Copy prompt" className="primary" />}
      </div>
      <ErrorNotice error={error} />
      {text && <textarea readOnly value={text} style={{ minHeight: 220 }} aria-label="Improvement prompt" />}
    </div>
  );
}

export function AgentFeedback({ serverId }: { serverId: string }) {
  const [rangeSecs, setRangeSecs] = useState(7 * 86400);
  const [version, setVersion] = useState("");
  const range = useMemo(() => {
    const end = new Date();
    return { start: fromDate(new Date(end.getTime() - rangeSecs * 1000)), end: fromDate(end) };
  }, [rangeSecs]);

  // All versions (for the selector and comparison), then the selected one.
  const all = useAsync(() => signalsApi.getAgentFeedback({ serverId, range }), [serverId, range]);
  const sel = useAsync(
    () => (version ? signalsApi.getAgentFeedback({ serverId, range, serverVersion: version }) : Promise.resolve(undefined)),
    [serverId, range, version],
  );
  const data = version ? sel.data : all.data;
  const versionTotals = (all.data?.versions ?? []).filter((v) => v.tool === "");
  const t = data?.total;
  const asks = (data?.campaigns ?? []).reduce((n, c) => n + Number(c.asks), 0);
  const answered = (data?.campaigns ?? []).reduce((n, c) => n + Number(c.answers), 0);
  const verdicts = t ? Number(t.useful + t.partlyUseful + t.notUseful + t.wrongTool) : 0;

  return (
    <div className="stack">
      <div className="row">
        <RangePicker value={rangeSecs} onChange={setRangeSecs} />
        <select aria-label="Server version" value={version} onChange={(e) => setVersion(e.target.value)}>
          <option value="">All versions</option>
          {versionTotals.map((v) => (
            <option key={v.serverVersion} value={v.serverVersion}>
              {v.serverVersion || "(no version)"} · {num(v.answers)} answers
            </option>
          ))}
        </select>
        <div style={{ flex: 1 }} />
        <a href={`#/servers/${serverId}/companion`} className="small">Agent companion settings</a>
      </div>
      <ErrorNotice error={all.error ?? sel.error} />

      <div className="grid tiles">
        <StatTile label="Answers" value={t ? num(t.answers) : "…"} foot="from agents" />
        <StatTile label="Useful" value={t ? (verdicts ? pct(Number(t.useful) / verdicts) : "–") : "…"} foot={t ? `${num(t.partlyUseful)} partly useful` : undefined} />
        <StatTile label="Not useful or wrong tool" value={t ? (verdicts ? pct(t.unhelpfulShare) : "–") : "…"} foot={t ? `${num(t.wrongTool)} wrong tool` : undefined} />
        <StatTile label="Response rate" value={data ? (asks ? pct(Math.min(answered / asks, 1)) : "–") : "…"} foot={asks ? `${num(answered)} of ${num(asks)} asks` : "no follow-up asks"} />
      </div>

      <Card title="Prompt for your coding agent" hint="what agents said, usability flags and the current tool definitions, as Markdown">
        <PromptBox serverId={serverId} range={range} version={version} />
        <p className="small muted" style={{ marginBottom: 0 }}>
          Agents connected to the Sancho MCP server get the same text from the <code>improve_mcp_server</code> prompt or the <code>get_improvement_brief</code> tool.
        </p>
      </Card>

      {data && data.tools.length === 0 && (
        <Card>
          <div className="empty">
            No agent answers yet. Switch on the feedback tool or a survey campaign in the{" "}
            <a href={`#/servers/${serverId}/companion`}>agent companion settings</a>; it needs a Sancho SDK with agent companion support.
          </div>
        </Card>
      )}

      {versionTotals.length > 1 && (
        <Card title="By server version" hint="newest first" flush>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Version</th>
                  <th className="num">Answers</th>
                  <th className="num">Useful</th>
                  <th className="num">Not useful or wrong tool</th>
                  <th className="num">Too much data</th>
                  <th>Answers from</th>
                </tr>
              </thead>
              <tbody>
                {versionTotals.map((v) => (
                  <tr key={v.serverVersion}>
                    <td className="mono">{v.serverVersion || <span className="muted">(none)</span>}</td>
                    <td className="num">{num(v.answers)}</td>
                    <td className="num">{pct(v.usefulShare)}</td>
                    <td className="num">{pct(v.unhelpfulShare)}</td>
                    <td className="num">{pct(v.tooMuchShare)}</td>
                    <td className="small muted">
                      {dateTime(toDate(v.firstAnswer))} – {dateTime(toDate(v.lastAnswer))}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>
      )}

      <div className="grid cols-2">
        {data?.tools.map((r) => (
          <Card key={r.tool} title={r.tool === "*" ? "Whole server (task debriefs)" : r.tool} hint={`${num(r.answers)} answers${r.definitions > 1 ? ` · definition changed ${r.definitions - 1}×` : ""}`}>
            <div className="stack" style={{ gap: 10 }}>
              <OutcomeBar row={r} />
              <table className="kv small">
                <tbody>
                  {r.dataFit.length > 0 && (
                    <tr><th>Data</th><td><Choices list={r.dataFit} labels={fitLabel} /></td></tr>
                  )}
                  {r.errorActionable.length > 0 && (
                    <tr><th>Errors clear</th><td><Choices list={r.errorActionable} /></td></tr>
                  )}
                  {r.taskComplete.length > 0 && (
                    <tr><th>Task done</th><td><Choices list={r.taskComplete} /></td></tr>
                  )}
                  {r.usedInstead.length > 0 && (
                    <tr><th>Used instead</th><td><Texts list={r.usedInstead} /></td></tr>
                  )}
                  {r.missing.length > 0 && (
                    <tr><th>Missing</th><td><Texts list={r.missing} /></td></tr>
                  )}
                  {r.goals.length > 0 && (
                    <tr><th>Goals</th><td><Texts list={r.goals} /></td></tr>
                  )}
                  {r.custom.map((c) => (
                    <tr key={c.key}>
                      <th>{c.key}</th>
                      <td>{c.choices.length > 0 ? <Choices list={c.choices} /> : <Texts list={c.texts} />}</td>
                    </tr>
                  ))}
                  {r.comments.length > 0 && (
                    <tr><th>Comments</th><td><Texts list={r.comments.map((text) => ({ text, count: 1n }) as CountedText)} /></td></tr>
                  )}
                </tbody>
              </table>
              {r.tool !== "*" && <PromptBox serverId={serverId} range={range} version={version} tool={r.tool} />}
            </div>
          </Card>
        ))}
      </div>

      {data && data.campaigns.length > 0 && (
        <Card title="Campaigns" flush>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Campaign</th>
                  <th className="num">Asks</th>
                  <th className="num">Answers</th>
                  <th className="num">Response rate</th>
                </tr>
              </thead>
              <tbody>
                {data.campaigns.map((c) => (
                  <tr key={c.campaignId}>
                    <td className="mono">{c.campaignId}</td>
                    <td className="num">{num(c.asks)}</td>
                    <td className="num">{num(c.answers)}</td>
                    <td className="num">{Number(c.asks) ? pct(c.responseRate) : "–"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>
      )}
      <p className="small muted">Answers are written by agents. Sancho redacts e-mail addresses, keys and long numbers, but treat the text as untrusted.</p>
    </div>
  );
}
