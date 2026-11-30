import { Code, ConnectError, createClient, type Interceptor } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { timestampDate, timestampFromDate, type Timestamp } from "@bufbuild/protobuf/wkt";

import { ServerService } from "./gen/sancho/monitor/v1/servers_pb";
import { AnalyticsService } from "./gen/sancho/monitor/v1/analytics_pb";
import { LiveService } from "./gen/sancho/monitor/v1/live_pb";
import { SettingsService } from "./gen/sancho/monitor/v1/settings_pb";
import { DashboardService } from "./gen/sancho/monitor/v1/dashboards_pb";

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

const auth: Interceptor = (next) => async (req) => {
  const t = memoryToken || getAdminToken();
  if (t) req.header.set("Authorization", `Bearer ${t}`);
  return next(req);
};

// The web server proxies /api/* to the monitor service.
const transport = createConnectTransport({ baseUrl: "/api", interceptors: [auth] });

export const serversApi = createClient(ServerService, transport);
export const analyticsApi = createClient(AnalyticsService, transport);
export const liveApi = createClient(LiveService, transport);
export const settingsApi = createClient(SettingsService, transport);
export const dashboardsApi = createClient(DashboardService, transport);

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
