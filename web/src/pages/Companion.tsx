import { useEffect, useState } from "react";
import { clone, create } from "@bufbuild/protobuf";
import { timestampDate, timestampFromDate } from "@bufbuild/protobuf/wkt";
import { companionApi, toDate } from "../api";
import { useAsync } from "../useAsync";
import {
  AnswerType,
  CampaignSchema,
  CollectionSchema,
  CompanionConfigSchema,
  MethodScope,
  PayloadCapture,
  RatingMode,
  ResultRatingSchema,
  SurveyQuestionSchema,
  SurveysSchema,
  type Campaign,
  type CompanionConfig,
  type ResultRating,
  type SurveyQuestion,
} from "../gen/sancho/companion/v1/companion_pb";

/** The config's result rating settings, created on first edit. */
function rating(c: CompanionConfig): ResultRating {
  c.surveys!.resultRating ??= create(ResultRatingSchema);
  return c.surveys!.resultRating;
}
import { Card, ErrorNotice } from "../components/ui";
import { ago, num } from "../format";
import {
  DEFAULT_RATE_TOOL_NAME,
  DEFAULT_TOOL_NAME,
  FEEDBACK_TOOL_DESCRIPTION,
  RATE_TOOL_SCHEMA,
  RESULT_ID_META,
  debriefText,
  defaultRateInstructions,
  feedbackToolSchema,
  followUpText,
  rateToolDescription,
  type QuestionLike,
} from "../companionText";

// Settings of the Sancho agent companion for one MCP server (ADR 0016).

const list = (v: string) => v.split(",").map((s) => s.trim()).filter(Boolean);
const joined = (v: string[]) => v.join(", ");

const typeName: Record<AnswerType, QuestionLike["type"]> = {
  [AnswerType.UNSPECIFIED]: "text",
  [AnswerType.YES_NO]: "yes_no",
  [AnswerType.CHOICE]: "choice",
  [AnswerType.TEXT]: "text",
};

function triState(v: boolean | undefined): string {
  return v === undefined ? "" : v ? "on" : "off";
}
function fromTriState(v: string): boolean | undefined {
  return v === "" ? undefined : v === "on";
}

function localInput(ts?: { seconds: bigint; nanos: number }): string {
  if (!ts) return "";
  const d = timestampDate(ts as never);
  const off = d.getTimezoneOffset() * 60000;
  return new Date(d.getTime() - off).toISOString().slice(0, 16);
}

function emptyConfig(): CompanionConfig {
  return create(CompanionConfigSchema, { collection: create(CollectionSchema), surveys: create(SurveysSchema) });
}

export function Companion({ serverId }: { serverId: string }) {
  const res = useAsync(() => companionApi.getCompanionConfig({ serverId }), [serverId]);
  const [cfg, setCfg] = useState<CompanionConfig>(emptyConfig);
  const [revision, setRevision] = useState(0n);
  const [error, setError] = useState<unknown>();
  const [saved, setSaved] = useState(false);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!res.data) return;
    const c = res.data.config ?? emptyConfig();
    c.collection ??= create(CollectionSchema);
    c.surveys ??= create(SurveysSchema);
    setCfg(c);
    setRevision(res.data.revision);
  }, [res.data]);

  const update = (f: (c: CompanionConfig) => void) => {
    setSaved(false);
    setCfg((prev) => {
      const next = clone(CompanionConfigSchema, prev);
      f(next);
      return next;
    });
  };

  const save = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(undefined);
    setSaved(false);
    try {
      const out = await companionApi.updateCompanionConfig({ serverId, config: cfg, revision });
      setRevision(out.revision);
      setSaved(true);
      res.reload();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };

  const col = cfg.collection!;
  const sv = cfg.surveys!;
  const toolName = sv.toolName || DEFAULT_TOOL_NAME;
  const rr = sv.resultRating ?? create(ResultRatingSchema);
  const rateName = rr.toolName || DEFAULT_RATE_TOOL_NAME;
  // Server-wide questions plus those of running experiments' campaigns (ADR 0023), as SDKs get them.
  const questions: QuestionLike[] = [...sv.questions, ...sv.campaigns.filter((c) => c.enabled).flatMap((c) => c.questions)].map((q) => ({
    key: q.key || "key", text: q.text, type: typeName[q.type], choices: q.choices,
  }));
  const anyCampaign = sv.campaigns.some((c) => c.enabled);

  return (
    <form className="stack" onSubmit={save}>
      <ErrorNotice error={res.error} />
      <Card title="Agent companion" hint="the Sancho SDK inside this MCP server">
        <p className="small" style={{ marginTop: 0 }}>
          The companion records how agents use this server. Here you choose what it collects and whether it asks agents if the tools helped.
          SDK instances pick up changes within about 5 minutes; settings the server's code does not allow stay off.
        </p>
        <div className="row small">
          {res.data && (
            <span className="muted">
              {revision ? `Revision ${revision}, saved ${ago(toDate(res.data.updatedTime))} by ${res.data.updatedBy}` : "Defaults (nothing saved yet)"}
            </span>
          )}
        </div>
        {res.data && res.data.instances.length > 0 && (
          <table className="kv small" style={{ marginTop: 8 }}>
            <tbody>
              {res.data.instances.map((i) => (
                <tr key={`${i.supported}-${i.revision}`}>
                  <th>{!i.supported ? "No companion support" : i.revision ? `Revision ${i.revision}` : "Defaults"}</th>
                  <td>
                    {num(i.instances)} SDK instance{Number(i.instances) === 1 ? "" : "s"} in the last hour
                    {i.ceiling.length > 0 && <span className="muted"> · blocked by code: {i.ceiling.join(", ")}</span>}
                    {!i.supported && <span className="muted"> · update the Sancho SDK to use these settings</span>}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Card>

      <Card title="What the SDK collects">
        <div className="grid cols-2">
          <label className="field">
            Arguments and results
            <select value={col.capturePayloads} onChange={(e) => update((c) => (c.collection!.capturePayloads = Number(e.target.value) as PayloadCapture))}>
              <option value={PayloadCapture.UNSPECIFIED}>As set in the server's code</option>
              <option value={PayloadCapture.OFF}>Off</option>
              <option value={PayloadCapture.ARGUMENTS}>Arguments (needs capturePayloads: 'remote' in code)</option>
              <option value={PayloadCapture.ARGUMENTS_AND_RESULTS}>Arguments and results (needs 'remote' in code)</option>
            </select>
          </label>
          <label className="field">
            User and account ids
            <select value={triState(col.identities)} onChange={(e) => update((c) => (c.collection!.identities = fromTriState(e.target.value)))}>
              <option value="">As set in the server's code</option>
              <option value="off">Off</option>
              <option value="on">On (needs the server's code to allow it)</option>
            </select>
          </label>
          <label className="field">
            Client capabilities
            <select value={triState(col.clientCapabilities)} onChange={(e) => update((c) => (c.collection!.clientCapabilities = fromTriState(e.target.value)))}>
              <option value="">On</option>
              <option value="off">Off</option>
            </select>
          </label>
          <label className="field">
            Tool catalog
            <select value={triState(col.catalog)} onChange={(e) => update((c) => (c.collection!.catalog = fromTriState(e.target.value)))}>
              <option value="">As set in the server's code</option>
              <option value="off">Off</option>
            </select>
          </label>
          <label className="field">
            Methods
            <select value={col.methods} onChange={(e) => update((c) => (c.collection!.methods = Number(e.target.value) as MethodScope))}>
              <option value={MethodScope.UNSPECIFIED}>All requests</option>
              <option value={MethodScope.CALLS_ONLY}>Only tool, prompt and resource calls</option>
            </select>
          </label>
        </div>
      </Card>

      <Card title="Result rating" hint="a simple thumbs up or down on each result">
        <div className="stack" style={{ gap: 12 }}>
          <p className="small muted" style={{ margin: 0 }}>
            Every successful tool result carries its ID in <span className="mono">_meta["{RESULT_ID_META}"]</span>, and a tool records whether a result
            gave the user what they needed. Ratings appear under Clients &amp; ratings and in get_feedback.
          </p>
          <div className="grid cols-2">
            <label className="field">
              Offer the rating tool
              <select value={rr.mode} onChange={(e) => update((c) => (rating(c).mode = Number(e.target.value) as RatingMode))}>
                <option value={RatingMode.UNSPECIFIED}>As set in the server's code (off by default)</option>
                <option value={RatingMode.OFF}>Off</option>
                <option value={RatingMode.AGENT}>To the model: it rates results itself</option>
                <option value={RatingMode.APP}>Only to the server's own view (hidden from the model)</option>
              </select>
            </label>
            <label className="field">
              Rating tool name
              <input value={rr.toolName} placeholder={DEFAULT_RATE_TOOL_NAME} onChange={(e) => update((c) => (rating(c).toolName = e.target.value.trim()))} />
            </label>
          </div>
          {rr.mode === RatingMode.AGENT && (
            <>
              <label className="check">
                <input type="checkbox" checked={rr.resultIdInText !== false} onChange={(e) => update((c) => (rating(c).resultIdInText = e.target.checked ? undefined : false))} />
                End each result with a "Result ID: …" line the model can quote
              </label>
              <label className="check">
                <input type="checkbox" checked={rr.instructions !== ""} onChange={(e) => update((c) => (rating(c).instructions = e.target.checked ? undefined : ""))} />
                Add a paragraph to the server instructions asking the model to rate results
              </label>
              {rr.instructions !== "" && (
                <label className="field">
                  Instructions paragraph
                  <textarea rows={3} maxLength={1000} value={rr.instructions ?? ""} placeholder={defaultRateInstructions(rateName)}
                    onChange={(e) => update((c) => (rating(c).instructions = e.target.value || undefined))} />
                </label>
              )}
              <p className="small muted" style={{ margin: 0 }}>
                Directory reviewers may see the model make a tool call the user did not ask for. If that matters for a submission, use "Only to the
                server's own view" until it is listed.
              </p>
            </>
          )}
        </div>
      </Card>

      <Card title="Agent feedback" hint="ask agents whether the tools helped">
        <div className="stack" style={{ gap: 12 }}>
          <label className="check">
            <input type="checkbox" checked={sv.feedbackTool || anyCampaign} disabled={anyCampaign}
              onChange={(e) => update((c) => (c.surveys!.feedbackTool = e.target.checked))} />
            Offer agents the feedback tool{anyCampaign && <span className="muted small"> (on while a campaign runs)</span>}
          </label>
          <div className="grid cols-2">
            <label className="field">
              Feedback tool name
              <input value={sv.toolName} placeholder={DEFAULT_TOOL_NAME} onChange={(e) => update((c) => (c.surveys!.toolName = e.target.value.trim()))} />
            </label>
            <label className="field">
              Asks per session (max)
              <input type="number" min={0} max={10} value={sv.maxAsksPerSession || ""} placeholder="3"
                onChange={(e) => update((c) => (c.surveys!.maxAsksPerSession = Number(e.target.value) || 0))} />
            </label>
            <label className="field">
              Calls between asks (min)
              <input type="number" min={0} max={1000} value={sv.minCallsBetweenAsks || ""} placeholder="10"
                onChange={(e) => update((c) => (c.surveys!.minCallsBetweenAsks = Number(e.target.value) || 0))} />
            </label>
          </div>
          <p className="small muted" style={{ margin: 0 }}>
            Built-in questions: was the result useful, was the data the right size, which tools the agent used instead, what was missing, the agent's goal,
            whether an error said what to change, and comments. Add up to three of your own.
          </p>
          {sv.questions.map((q, i) => (
            <QuestionEditor key={i} q={q} onChange={(f) => update((c) => f(c.surveys!.questions[i]))} onRemove={() => update((c) => c.surveys!.questions.splice(i, 1))} />
          ))}
          {sv.questions.length < 3 && (
            <div>
              <button type="button" onClick={() => update((c) => c.surveys!.questions.push(create(SurveyQuestionSchema, { type: AnswerType.YES_NO })))}>
                Add a question
              </button>
            </div>
          )}
        </div>
      </Card>

      <Card title="Survey campaigns" hint="when and how often the companion asks">
        <div className="stack" style={{ gap: 12 }}>
          <p className="small muted" style={{ margin: 0 }}>
            A campaign adds a short ask to a sample of tool results ("follow-up") or asks about the whole task after a finishing tool or many calls
            ("debrief"). Limit it to server versions to compare a new release with the previous one.
          </p>
          {sv.campaigns.map((cp, i) =>
            isExperimentCampaign(cp) ? (
              <div key={i} className="card" style={{ padding: 12 }}>
                <div className="row">
                  <span className="badge warning">experiment</span>
                  <strong>{cp.name || cp.id}</strong>
                  <span className="small muted">
                    {cp.questions.length} question{cp.questions.length === 1 ? "" : "s"} · {cp.tools.join(", ")}
                  </span>
                  <div style={{ flex: 1 }} />
                  <a href={`#/servers/${serverId}/experiments`} className="small">Manage in Experiments</a>
                </div>
              </div>
            ) : (
              <CampaignEditor key={i} cp={cp} onChange={(f) => update((c) => f(c.surveys!.campaigns[i]))} onRemove={() => update((c) => c.surveys!.campaigns.splice(i, 1))} />
            ),
          )}
          {sv.campaigns.length < 10 && (
            <div>
              <button type="button" onClick={() => update((c) => c.surveys!.campaigns.push(create(CampaignSchema, { id: `campaign-${c.surveys!.campaigns.length + 1}`, enabled: true, followUp: true, sampleRate: 0.05 })))}>
                Add a campaign
              </button>
            </div>
          )}
        </div>
      </Card>

      <Card title="What agents will see" hint="preview">
        <div className="stack" style={{ gap: 8 }}>
          {(rr.mode === RatingMode.AGENT || rr.mode === RatingMode.APP) && (
            <>
              <div className="small muted">The rating tool{rr.mode === RatingMode.APP ? " (hidden from the model)" : ""}:</div>
              <pre className="block">{JSON.stringify({ name: rateName, title: "Rate a result", description: rateToolDescription(rr.mode === RatingMode.APP), inputSchema: RATE_TOOL_SCHEMA }, null, 2)}</pre>
              {rr.mode === RatingMode.AGENT && rr.resultIdInText !== false && (
                <>
                  <div className="small muted">The last line of each successful result:</div>
                  <pre className="block">Result ID: 3f2a9c1e-0b7d-4e6f-8a1b-2c3d4e5f6a7b</pre>
                </>
              )}
              {rr.mode === RatingMode.AGENT && rr.instructions !== "" && (
                <>
                  <div className="small muted">Added to the server instructions:</div>
                  <pre className="block" style={{ whiteSpace: "pre-wrap" }}>{rr.instructions || defaultRateInstructions(rateName)}</pre>
                </>
              )}
            </>
          )}
          <div className="small muted">The feedback tool, added to tools/list:</div>
          <pre className="block">{JSON.stringify({ name: toolName, description: FEEDBACK_TOOL_DESCRIPTION, inputSchema: feedbackToolSchema(questions) }, null, 2)}</pre>
          <div className="small muted">A follow-up ask, added as one text block to a sampled tool result:</div>
          <pre className="block" style={{ whiteSpace: "pre-wrap" }}>{followUpText(toolName, "fb-3f2a9c1e0b7d4e6f8a1b2c3d4e5f6a7b", false)}</pre>
          <div className="small muted">A task debrief:</div>
          <pre className="block" style={{ whiteSpace: "pre-wrap" }}>{debriefText(toolName, "fb-3f2a9c1e0b7d4e6f8a1b2c3d4e5f6a7b")}</pre>
        </div>
      </Card>

      <div className="row">
        <button type="submit" className="primary" disabled={busy || !res.data}>{busy ? "Saving…" : "Save"}</button>
        {saved && <span className="notice success small">Saved. SDK instances apply it within about 5 minutes.</span>}
      </div>
      <ErrorNotice error={error} />
    </form>
  );
}

function QuestionEditor({ q, onChange, onRemove }: { q: SurveyQuestion; onChange: (f: (q: SurveyQuestion) => void) => void; onRemove: () => void }) {
  return (
    <div className="card" style={{ padding: 12 }}>
      <div className="grid cols-2">
        <label className="field">
          Key
          <input value={q.key} placeholder="found_price" onChange={(e) => onChange((x) => (x.key = e.target.value.trim()))} />
        </label>
        <label className="field">
          Answer
          <select value={q.type} onChange={(e) => onChange((x) => (x.type = Number(e.target.value) as AnswerType))}>
            <option value={AnswerType.YES_NO}>Yes / no</option>
            <option value={AnswerType.CHOICE}>One of several choices</option>
            <option value={AnswerType.TEXT}>Short text</option>
          </select>
        </label>
        <label className="field" style={{ gridColumn: "1 / -1" }}>
          Question
          <input value={q.text} maxLength={200} placeholder="Did the result include the price?" onChange={(e) => onChange((x) => (x.text = e.target.value))} />
        </label>
        {q.type === AnswerType.CHOICE && (
          <label className="field">
            Choices (comma-separated)
            <ListInput value={q.choices} onCommit={(v) => onChange((x) => (x.choices = v))} />
          </label>
        )}
        <label className="field">
          Only for tools (comma-separated, empty = all)
          <ListInput value={q.tools} onCommit={(v) => onChange((x) => (x.tools = v))} />
        </label>
      </div>
      <button type="button" className="link small" onClick={onRemove}>Remove question</button>
    </div>
  );
}

/** Campaigns that improvement experiments add (ADR 0023) are managed in the Experiments tab. */
function isExperimentCampaign(cp: Campaign): boolean {
  return cp.id.startsWith("exp-") && cp.name.startsWith("Experiment: ");
}

function CampaignEditor({ cp, onChange, onRemove }: { cp: Campaign; onChange: (f: (c: Campaign) => void) => void; onRemove: () => void }) {
  return (
    <div className="card" style={{ padding: 12 }}>
      <div className="row" style={{ marginBottom: 8 }}>
        <label className="check"><input type="checkbox" checked={cp.enabled} onChange={(e) => onChange((x) => (x.enabled = e.target.checked))} /> Enabled</label>
        <label className="check"><input type="checkbox" checked={cp.followUp} onChange={(e) => onChange((x) => (x.followUp = e.target.checked))} /> Follow-up asks</label>
        <label className="check"><input type="checkbox" checked={cp.debrief} onChange={(e) => onChange((x) => (x.debrief = e.target.checked))} /> Task debriefs</label>
      </div>
      <div className="grid cols-2">
        <label className="field">
          Id
          <input value={cp.id} onChange={(e) => onChange((x) => (x.id = e.target.value.trim().toLowerCase()))} />
        </label>
        <label className="field">
          Name
          <input value={cp.name} onChange={(e) => onChange((x) => (x.name = e.target.value))} />
        </label>
        <label className="field">
          Share of results asked (%, max 20)
          <input type="number" min={0} max={20} step={0.5} value={cp.sampleRate ? +(cp.sampleRate * 100).toFixed(2) : ""} placeholder="5"
            onChange={(e) => onChange((x) => (x.sampleRate = Math.min(Number(e.target.value) || 0, 20) / 100))} />
        </label>
        <label className="field">
          Server versions (comma-separated, "2.*" for a prefix; empty = all)
          <ListInput value={cp.serverVersions} onCommit={(v) => onChange((x) => (x.serverVersions = v))} />
        </label>
        <label className="field">
          Tools to ask about (empty = all)
          <ListInput value={cp.tools} onCommit={(v) => onChange((x) => (x.tools = v))} />
        </label>
        {cp.debrief && (
          <>
            <label className="field">
              Tools that finish a task (debrief after a successful call)
              <ListInput value={cp.finishingTools} onCommit={(v) => onChange((x) => (x.finishingTools = v))} />
            </label>
            <label className="field">
              Debrief after this many calls
              <input type="number" min={0} max={1000} value={cp.debriefAfterCalls || ""} placeholder="15"
                onChange={(e) => onChange((x) => (x.debriefAfterCalls = Number(e.target.value) || 0))} />
            </label>
          </>
        )}
        <label className="field">
          Starts
          <input type="datetime-local" value={localInput(cp.startTime)}
            onChange={(e) => onChange((x) => (x.startTime = e.target.value ? timestampFromDate(new Date(e.target.value)) : undefined))} />
        </label>
        <label className="field">
          Ends
          <input type="datetime-local" value={localInput(cp.endTime)}
            onChange={(e) => onChange((x) => (x.endTime = e.target.value ? timestampFromDate(new Date(e.target.value)) : undefined))} />
        </label>
      </div>
      <button type="button" className="link small" onClick={onRemove}>Remove campaign</button>
    </div>
  );
}

/** A comma-separated list input that commits on blur and follows outside changes. */
function ListInput({ value, onCommit }: { value: string[]; onCommit: (v: string[]) => void }) {
  const [text, setText] = useState(joined(value));
  const outside = joined(value);
  useEffect(() => setText(outside), [outside]);
  return <input value={text} onChange={(e) => setText(e.target.value)} onBlur={() => onCommit(list(text))} />;
}
