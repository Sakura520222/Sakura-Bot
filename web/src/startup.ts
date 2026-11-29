import type { StartupDashboard, StartupSession, StartupState } from "./api/startup";

async function fetchJSON<T>(path: string): Promise<T | null> {
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), 15_000);
  try {
    const response = await fetch(path, { credentials: "same-origin", cache: "no-store", signal: controller.signal });
    return response.ok ? await response.json() as T : null;
  } catch {
    return null;
  } finally {
    clearTimeout(timeout);
  }
}

const path = location.pathname.replace(/\/+$/, "") || "/";
const wiki = path === "/wiki" || path.startsWith("/wiki/");
let usesLegacyToken = true;
try {
  const color = localStorage.getItem("sakura_bot_theme");
  const dark = color === "dark" || (color !== "light" && matchMedia("(prefers-color-scheme: dark)").matches);
  document.documentElement.classList.toggle("dark", dark);
  usesLegacyToken = Boolean(localStorage.getItem("sakura_bot_token"));
} catch {
  // The normal API client handles restricted contexts and legacy tokens.
}
if (!wiki && !usesLegacyToken && window.__sakuraStartup === undefined) {
  const session = fetchJSON<StartupSession>("/api/v1/auth/session");
  const startup: StartupState = { session, dashboard: null };
  window.__sakuraStartup = startup;
  if (path === "/") {
    startup.dashboard = session.then(async (envelope) => {
      const auth = envelope?.data;
      if (window.__sakuraStartup !== startup || !auth?.authenticated || auth.legacy_admin_access === false) return null;
      const response = await fetchJSON<StartupDashboard>("/api/dashboard");
      return response?.success ? { user: auth.user_id ?? auth.username, tenant: auth.tenant_id, response } : null;
    });
  }
}
