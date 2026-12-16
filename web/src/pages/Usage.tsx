import { useState } from "react";
import { usageApi } from "../api";
import { useAsync } from "../useAsync";
import { Card, ErrorNotice, StatTile } from "../components/ui";
import { Columns, Meter, PartsBar, ShareList } from "../components/UsageCharts";
import { bytes, num, short } from "../format";
import { Role, type GetCurrentUserResponse } from "../gen/sancho/account/v1/account_pb";
import type { UsagePoint } from "../gen/sancho/monitor/v1/usage_pb";

const PERIODS = [7, 30, 90, 365] as const;

const dayLabel = (iso: string) => new Date(`${iso}T00:00:00Z`).toLocaleDateString(undefined, { month: "short", day: "numeric", timeZone: "UTC" });

/** Days to weeks past 90 points, so long periods stay readable. */
function weekly(points: UsagePoint[]): { label: string; events: number; ignored: number }[] {
  const rows = points.map((p) => ({ label: dayLabel(p.day), events: Number(p.events), ignored: Number(p.ignoredEvents) }));
  if (rows.length <= 90) return rows;
  const out = [];
  for (let i = 0; i < rows.length; i += 7) {
    const w = rows.slice(i, i + 7);
    out.push({ label: w[0].label, events: w.reduce((a, r) => a + r.events, 0), ignored: w.reduce((a, r) => a + r.ignored, 0) });
  }
  return out;
}

/**
 * Usage: how much the team stores (the size of the raw events it keeps, which retention ages
 * out), against the deployment's limit when there is one; what it is made of; and activity.
 */
export function Usage({ me }: { me?: GetCurrentUserResponse }) {
  const [days, setDays] = useState<number>(30);
  const u = useAsync(() => usageApi.getUsage({ days }), [days]);
  const q = me?.storageQuota;
  const d = u.data;
  const isAdmin = !me || me.operator || me.role === Role.OWNER;
  const stored = Number(d?.storedBytes ?? 0);
  const used = q && q.usedBytes > 0n ? Number(q.usedBytes) : stored;
  const limit = Number(q?.limitBytes ?? 0);
  const payload = Number(d?.payloadBytes ?? 0);
  const growth = d?.growth ?? [];

  return (
    <main>
      <div className="page-head">
        <h1>Usage</h1>
        <span className="sub">{me?.organization?.name}</span>
      </div>
      <div className="stack">
        <ErrorNotice error={u.error} />
        {q && limit > 0 && (
          <Card title="Storage" hint={q.label}>
            <div className="meter-head">
              <strong className="meter-value">{bytes(used)}</strong>
              <span className="muted">of {bytes(limit)} used</span>
              <span className="muted">{Math.round((used / limit) * 100)}%</span>
            </div>
            <Meter used={used} limit={limit} label="Storage used" />
            {q.detail && <p className="muted small" style={{ margin: "8px 0 0" }}>{q.detail}</p>}
            {q.notice && <div className="notice warn" style={{ marginTop: 12 }}>{q.notice}</div>}
            <div className="row" style={{ marginTop: 12 }}>
              {isAdmin && (
                <a href="#/settings/retention">Shorten retention</a>
              )}
              {q.url && (
                <a href={q.url}>{q.urlLabel || "Get more storage"}</a>
              )}
            </div>
          </Card>
        )}
        <div className="grid tiles">
          <StatTile label="Stored now" value={bytes(stored)} foot={`${num(d?.storedEvents ?? 0n)} events`} />
          <StatTile label="Raw event retention" value={`${d?.eventRetentionDays ?? "–"} days`} foot={isAdmin ? <a href="#/settings/retention">Change</a> : "Set by admins"} />
          <StatTile label="Captured payloads" value={stored ? `${Math.round((payload / stored) * 100)}%` : "–"} foot={bytes(payload)} />
          <StatTile label={`Events, last ${days} days`} value={short((d?.activity ?? []).reduce((a, p) => a + Number(p.events), 0))}
            foot={d && d.ignoredEvents > 0n ? `${num(d.ignoredEvents)} ignored at the limit` : "all stored"} />
        </div>
        <Card title="Storage over time" hint={d?.growthWeekly ? "per week" : "per day"}>
          <Columns
            title="Storage kept at the end of each day"
            columns={growth.map((p) => ({ label: dayLabel(p.day), values: [Number(p.storedBytes)] }))}
            series={[{ label: "Stored", color: "var(--series-1)" }]}
            format={bytes}
          />
          <p className="muted small" style={{ margin: "8px 0 0" }}>
            Storage is the size of the raw events Sancho keeps (arguments and results when a server captures them, and
            metadata). Events leave after the retention period, so storage levels off. Per-minute rollups, catalog snapshots
            and survey answers are small and not counted. {isAdmin && <>Shorter retention frees space within a few hours.</>}
          </p>
        </Card>
        <div className="grid cols-2">
          <Card title="By MCP server">
            <ShareList
              rows={(d?.byServer ?? []).map((s) => ({ key: s.key, label: s.label, value: Number(s.bytes), extra: Number(s.events) }))}
              format={bytes}
              second={(v) => `${short(v)} events`}
              empty="Nothing stored yet"
            />
          </Card>
          <Card title="By method">
            <ShareList
              rows={(d?.byKind ?? []).map((s) => ({ key: s.key, label: s.label, value: Number(s.bytes), extra: Number(s.events) }))}
              format={bytes}
              second={(v) => `${short(v)} events`}
              empty="Nothing stored yet"
            />
          </Card>
          <Card title="Payloads and metadata">
            <PartsBar
              format={bytes}
              parts={[
                { key: "payload", label: "Captured arguments and results", value: payload, color: "var(--series-2)" },
                { key: "meta", label: "Metadata", value: Math.max(0, stored - payload), color: "var(--series-1)" },
              ]}
            />
            <p className="muted small" style={{ margin: "8px 0 0" }}>Payloads are stored only for servers that turn on capture in the SDK.</p>
          </Card>
          <Card title="By age" hint="what a shorter retention would remove">
            <ShareList
              rows={(d?.byAge ?? []).map((a) => ({ key: String(a.olderThanDays), label: `Older than ${a.olderThanDays} days`, value: Number(a.bytes), extra: Number(a.events) }))}
              format={bytes}
              second={(v) => `${short(v)} events`}
            />
          </Card>
        </div>
        <div className="row">
          <h2 style={{ margin: 0 }}>Activity</h2>
          <div className="segmented" role="group" aria-label="Period">
            {PERIODS.map((p) => (
              <button key={p} className={p === days ? "on" : undefined} onClick={() => setDays(p)}>
                {p} days
              </button>
            ))}
          </div>
        </div>
        <Card title="Events per day">
          <Columns
            title="Events received per day"
            columns={weekly(d?.activity ?? []).map((r) => ({ label: r.label, values: [r.events, r.ignored] }))}
            series={[
              { label: "Stored", color: "var(--series-1)" },
              { label: "Ignored at the limit", color: "var(--warning)" },
            ]}
            format={short}
          />
        </Card>
        <div className="grid cols-2">
          <Card title="By MCP server">
            <ShareList
              rows={(d?.activityByServer ?? []).map((s) => ({ key: s.key, label: s.label, value: Number(s.events), extra: Number(s.bytes) }))}
              format={(v) => `${short(v)} events`}
              second={bytes}
              empty="No events in this period"
            />
          </Card>
          <Card title="By client">
            <ShareList
              rows={(d?.activityByClient ?? []).map((s) => ({ key: s.key || "-", label: s.label, value: Number(s.events) }))}
              format={(v) => `${short(v)} events`}
              empty="No events in this period"
            />
          </Card>
        </div>
      </div>
    </main>
  );
}
