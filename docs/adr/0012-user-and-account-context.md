# ADR 0012 — User and account context for events

- Status: **Proposed**
- Date: 2026-12-03

## Context
An event knows the AI client (name, version, User-Agent; ADR 0011) but not which end user or
which customer account of the monitored MCP server made the call. Server authors ask
"how many of our users use the server", "which customers hit errors", "do pro accounts use
tool X". MCP itself carries no user identity. Remote servers know it from their own OAuth
(token subject, organization claim) or API keys; local stdio servers usually know nothing.

Analytics products solve this with an explicit identify call (Sentry `setUser`, Segment
`identify`/`group`). User ids are personal data in most jurisdictions, so the default has to
be privacy-preserving and nothing may be collected behind the author's back.

## Decision
1. **Explicit, author-provided context only.** SDKs add an identify API: a resolver callback
   (`identify(ctx)`, called once per request with what the SDK already has: method, target,
   the MCP SDK's auth info object, HTTP headers, session id) and a per-request setter
   (`setIdentity` / `SetIdentity(ctx, …)` / `set_identity`) callable from a handler. Setter
   fields override the resolver's; traits merge. The SDK never reads tokens, headers or claims
   by itself. No `SANCHO_TOKEN` → no-op (the resolver is never called). Errors in the resolver
   are caught; the event is sent without identity. TypeScript, Go and Python ship it now; .NET
   and Rust are follow-ups.
2. **Three fields** on `McpEvent` (22 `user_id`, 23 `account_id`, 24 `traits`) and on the
   monitor's `Event` (24–26). Traits are at most 8 low-cardinality labels (keys 64 bytes,
   values 128 bytes), e.g. `plan=pro`; they are meant for the account's segment, not personal
   data. Ids are at most 128 bytes. The collector trims, strips control characters, truncates
   and keeps traits deterministically (sorted keys).
3. **Hashed by default, in the SDK.** `userId` and `accountId` leave the server process as the
   first 32 hex characters (128 bits) of HMAC-SHA256 keyed with a salt
   (`identitySalt` option or `SANCHO_IDENTITY_SALT`), or of SHA-256 without one. All SDKs use
   the same function and test vectors, so a server built from several languages counts a user
   once. Raw ids are sent only after an explicit code-level opt-out
   (`hashIdentities: false`); there is deliberately no environment variable for it. Hashing
   happens before `beforeSend`, which can still change or drop the fields. Sancho never sees
   the salt and cannot reverse the hashes; the server author can recompute a hash to look a
   user up. Unsalted hashes of guessable ids (e-mail addresses, small integers) can be
   reversed by guessing, so the docs recommend a salt; this is pseudonymization, not
   anonymization.
4. **Storage.** ClickHouse migration 0004 adds `events.user_id`, `events.account_id`
   (`String`, bloom-filter indexes) and `events.traits` (`Map(LowCardinality(String), String)`).
   The per-minute rollup does **not** get user or account dimensions: one row per user per
   minute would multiply its size by the number of active users. It gets two mergeable
   distinct-count states instead, `users` and `accounts` (`AggregateFunction(uniq, String)`,
   filled by the recreated `events_1m_mv`). A unit test fails if a later migration recreates
   the view without them.
5. **API.** `Dimension` gets `USER` (9) and `ACCOUNT` (10) for filters, breakdowns and
   time-series splits, in the API, the Sancho MCP tools (`user`, `account`) and the UI.
   `Stats` gets `active_users` / `active_accounts` (24, 25; approximate, not additive across
   rows), so the overview, every time-series point and every breakdown row carry distinct
   users/accounts. Queries that filter or split by user or account read raw events through a
   pre-aggregation shaped like `events_1m` (`rawRollup` in `pkg/monitor/query.go`); all other
   queries are unchanged and keep using the rollup. Tenancy is unchanged: the new dimensions
   only narrow queries that the `TenantInterceptor` has already scoped to a server of the
   caller's organization.
6. **Retention** follows ADR 0007: ids and traits on raw events expire with the organization's
   event retention; the `uniq` states expire with the rollup retention. Splits and filters by
   user or account therefore cover the raw-event retention only, while active-user counts
   cover the rollup retention. A user's events can be removed before that with an
   `ALTER TABLE events DELETE WHERE user_id = …` mutation by the operator; the rollup states
   cannot be edited per user, but they hold no ids, only HyperLogLog-style sketches.
7. **Open core.** The engine has only the fields, storage, queries and SDK API. Anything that
   turns users or accounts into business logic — billing by active users, plan limits on
   identified users, CRM enrichment, per-customer reporting for a hosted service — stays in
   the private distribution, which can read the same columns or add its own tables through
   the existing extension points. The BigQuery exporter does not export the new columns yet
   (follow-up, together with `user_agent`).

## Consequences
- Server authors get "active users", "errors per customer" and per-plan segmentation with a
  few lines of code, without Sancho ever holding raw ids by default.
- Rollup rows grow by two small sketches; rows written before 0004 count no users.
- User/account filters and splits cost a raw-event scan (bounded by server, time range and the
  bloom-filter indexes). Fine for the default 30-day raw retention; large servers may want a
  dedicated per-account rollup later.
- Changing the salt re-keys every user and account: counts across the change double-count.
- Traits are not validated beyond size: authors can still put personal data there. The docs
  say not to, and `beforeSend` / the collector limits bound the damage.
- Distinct counts use ClickHouse `uniq` (adaptive sampling, ~1–2 % error at large counts).
