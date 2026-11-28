import type { AuthSessionData } from "./auth";

export interface StartupSession {
  data?: AuthSessionData;
}

export interface StartupDashboard {
  success?: boolean;
  data?: unknown;
}

export interface DashboardSnapshot {
  user?: string;
  tenant?: string;
  response: StartupDashboard;
}

export interface StartupState {
  session: Promise<StartupSession | null> | null;
  dashboard: Promise<DashboardSnapshot | null> | null;
}

declare global {
  interface Window {
    __sakuraStartup?: StartupState | null;
  }
}

export function discardStartup() {
  if (typeof window !== "undefined") window.__sakuraStartup = null;
}

export function takeStartupSession(): StartupState["session"] {
  const startup = typeof window === "undefined" ? null : window.__sakuraStartup;
  if (!startup) {
    discardStartup();
    return null;
  }
  const request = startup.session;
  startup.session = null;
  return request;
}

type DashboardSession = Readonly<Pick<AuthSessionData, "authenticated" | "user_id" | "username" | "tenant_id">>;

export async function takeStartupDashboard(session: DashboardSession | null): Promise<StartupDashboard | null> {
  const startup = typeof window === "undefined" ? null : window.__sakuraStartup;
  if (!startup?.dashboard || !session?.authenticated) return null;
  const request = startup.dashboard;
  startup.dashboard = null;
  const result = await request;
  if (window.__sakuraStartup !== startup || !result || result.user !== (session.user_id ?? session.username) || result.tenant !== session.tenant_id) return null;
  return result.response;
}
