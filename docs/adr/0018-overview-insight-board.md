# ADR 0017 — The server Overview is an insight board

- Status: **Accepted**
- Date: 2026-12-05

## Context
The server Overview showed headline numbers and raw charts in a column capped at 1920px (1280px
before that). On a 2560px monitor a third of the screen stayed empty, and the page answered
"how many" but not the questions a server's developer opens it with: is anything broken, what
changed since yesterday, which tool or client is getting worse, and what exactly fails.
The MCP server's `get_health_report` and `compare_periods` tools already answer those for
agents; the web UI did not.

## Decision
1. **Fluid width.** Server pages and dashboards (`main.fluid`) fill the window with no cap.
   The Overview is a 12-column board whose cells span differently at ≥2200px, ≥1400px and
   ≥900px, and stack on phones, so it fills a laptop, a 1920px and a 2560px+ screen.
2. **Every number is compared with the previous period** of the same length. KPI tiles show
   the change (colored only when it is a real move: ≥5%, or ≥0.5 percentage points for
   rates) and a sparkline with the previous period dashed. Traffic, latency and error charts
   draw the previous period as a dashed line. The current and previous series are requested
   with the same fixed step so they line up bucket by bucket.
3. **Findings first.** A "What needs attention" panel lists findings, worst first, with an
   overall status (Healthy, Degraded, Needs attention). The rules are the ones in
   `pkg/mcptools/insights.go` (same thresholds), ported to `web/src/insights.ts`, plus:
   traffic and error spikes (robust z-score on the median absolute deviation, at least 6×MAD
   and 2× the median), new, gone and failing clients, abandoned sessions (ADR 0014), usability
   flags and recent tool-definition changes with before/after metrics (ADR 0013). Clicking a
   finding filters the board.
4. **Panels answer a question,** written under their title: tools and clients ranked by how
   much they degraded (error rate, error-rate change, slower, gone) with per-row deltas and
   signal badges; top errors grouped by tool and normalized message from the latest 500
   failed calls; session outcomes; server versions (did a release change things?); catalog
   coverage; tool sequences; methods, protocols, transports, client versions.
5. **No API change.** The board is built from existing monitor RPCs (about 20 requests per
   refresh, all in parallel). Optional auto-refresh (30 s, 1 min, 5 min).

## Consequences
- Findings in the UI and from the MCP tools agree because they share thresholds; a change to
  one must be made in both until the rules move server-side.
- Error grouping covers the latest 500 failed calls in the range; the panel says so when
  there were more. A server-side grouping RPC would remove that limit.
- Spike detection needs at least 12 buckets with data and runs per refresh in the browser.
