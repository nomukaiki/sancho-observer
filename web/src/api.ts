import { Code, ConnectError, createClient, type Interceptor } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { timestampDate, timestampFromDate, type Timestamp } from "@bufbuild/protobuf/wkt";

import { ServerService } from "./gen/sancho/monitor/v1/servers_pb";
import { AnalyticsService } from "./gen/sancho/monitor/v1/analytics_pb";
import { SignalsService } from "./gen/sancho/monitor/v1/signals_pb";
import { CompanionService } from "./gen/sancho/monitor/v1/companion_pb";
import { ExperimentService } from "./gen/sancho/monitor/v1/experiments_pb";
import { ResearchService } from "./gen/sancho/monitor/v1/research_pb";
import { LiveService } from "./gen/sancho/monitor/v1/live_pb";
import { SettingsService } from "./gen/sancho/monitor/v1/settings_pb";
import { DashboardService } from "./gen/sancho/monitor/v1/dashboards_pb";
import { AccountService } from "./gen/sancho/account/v1/account_pb";
import { UsageService } from "./gen/sancho/monitor/v1/usage_pb";

const TOKEN_KEY = "sancho.adminToken";

export function getAdminToken(): string {
  try {
    return localStorage.getItem(TOKEN_KEY) ?? "";
  } catch {
    return "";
  }
}

export function setAdminToken(token: string) {
  try {
    if (token) localStorage.setItem(TOKEN_KEY, token);
    else localStorage.removeItem(TOKEN_KEY);
  } catch {
    /* storage unavailable: token lives only for this page load */
  }
  memoryToken = token;
}

let memoryToken = getAdminToken();

// The organization the UI works in, sent as X-Sancho-Org. Users who belong to several
// organizations pick it in the top bar; the server falls back to its default otherwise.
const ORG_KEY = "sancho.org";
let memoryOrg = "";

export function getActiveOrg(): string {
  try {
    return localStorage.getItem(ORG_KEY) ?? memoryOrg;
  } catch {
    return memoryOrg;
  }
}

export function setActiveOrg(id: string) {
  memoryOrg = id;
  try {
    if (id) localStorage.setItem(ORG_KEY, id);
    else localStorage.removeItem(ORG_KEY);
  } catch {
    /* storage unavailable */
  }
}

// Distributions that sign users in with cookie sessions (see docs/open-core.md) expose a
// readable CSRF cookie that every API request must echo in X-Sancho-CSRF.
function csrfToken(): string {
  for (const part of document.cookie.split(";")) {
    const [k, ...v] = part.trim().split("=");
    if (k === "__Host-sancho_csrf" || k === "sancho_csrf") return decodeURIComponent(v.join("="));
  }
  return "";
}

const auth: Interceptor = (next) => async (req) => {
  const t = memoryToken || getAdminToken();
  if (t) req.header.set("Authorization", `Bearer ${t}`);
  const csrf = csrfToken();
  if (csrf && !t) req.header.set("X-Sancho-CSRF", csrf);
  const org = getActiveOrg();
  if (org && !t) req.header.set("X-Sancho-Org", org);
  return next(req);
};

// A same-origin path, or "" (never follow absolute or protocol-relative URLs).
function localPath(v: string | null | undefined): string {
  return v && v.startsWith("/") && !v.startsWith("//") ? v : "";
}

/** Where to sign in, when the server's 401 names a sign-in page (X-Sancho-Sign-In). */
export function signInUrl(err: unknown): string {
  return err instanceof ConnectError ? localPath(err.metadata.get("x-sancho-sign-in")) : "";
}

/** Reads the sign-out endpoint a server names on authenticated responses (X-Sancho-Sign-Out). */
export function signOutUrlFrom(headers: Headers): string {
  return localPath(headers.get("x-sancho-sign-out"));
}

/** Ends a cookie session: POST to the server's sign-out endpoint with the CSRF header. */
export async function signOut(url: string) {
  await fetch(url, { method: "POST", credentials: "same-origin", headers: { "X-Sancho-CSRF": csrfToken() } });
  setActiveOrg("");
}

// The web server proxies /api/* to the monitor service.
const transport = createConnectTransport({ baseUrl: "/api", interceptors: [auth] });

export const serversApi = createClient(ServerService, transport);
export const analyticsApi = createClient(AnalyticsService, transport);
export const signalsApi = createClient(SignalsService, transport);
export const companionApi = createClient(CompanionService, transport);
export const experimentsApi = createClient(ExperimentService, transport);
export const researchApi = createClient(ResearchService, transport);
export const liveApi = createClient(LiveService, transport);
export const settingsApi = createClient(SettingsService, transport);
export const dashboardsApi = createClient(DashboardService, transport);
export const accountApi = createClient(AccountService, transport);
export const usageApi = createClient(UsageService, transport);

export function isUnauthenticated(err: unknown): boolean {
  return err instanceof ConnectError && err.code === Code.Unauthenticated;
}

export function errorMessage(err: unknown): string {
  if (err instanceof ConnectError) return err.rawMessage || err.message;
  if (err instanceof Error) return err.message;
  return String(err);
}

export const toDate = (ts?: Timestamp) => (ts ? timestampDate(ts) : undefined);
export const fromDate = timestampFromDate;
