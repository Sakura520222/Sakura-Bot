import type { StartupDashboard, StartupSession, StartupState } from "./api/startup";

function preloadModules(page: "login" | "dashboard" | "forwarding") {
  const list = document.querySelector<HTMLMetaElement>(`meta[name="sakura-${page}-modules"]`);
  if (!list) return;
  const existing = new Set(Array.from(document.querySelectorAll<HTMLLinkElement>('link[rel="modulepreload"]'), (link) => link.href));
  for (const path of list.content.split(" ")) {
    if (!path.startsWith("/assets/")) continue;
    const url = new URL(path, location.origin).href;
    if (existing.has(url)) continue;
    const link = document.createElement("link");
    link.rel = "modulepreload";
    link.crossOrigin = "anonymous";
    link.href = url;
    document.head.appendChild(link);
    existing.add(url);
  }
}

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
if (path === "/" || path === "/login" || path === "/forwarding") {
  if (path === "/login") preloadModules("login");
  if (path === "/forwarding") preloadModules("forwarding");
  let usesLegacyToken = true;
  try {
    usesLegacyToken = Boolean(localStorage.getItem("sakura_bot_token"));
  } catch {
    // The normal API client still owns authentication in restricted contexts.
  }
  if (!usesLegacyToken && window.__sakuraStartup === undefined) {
    const session = fetchJSON<StartupSession>("/api/v1/auth/session");
    const startup: StartupState = { session, dashboard: null };
    window.__sakuraStartup = startup;
    if (path === "/") {
      startup.dashboard = session.then(async (envelope) => {
        const auth = envelope?.data;
        if (window.__sakuraStartup !== startup || !auth?.authenticated || auth.legacy_admin_access === false) return null;
        preloadModules("dashboard");
        const response = await fetchJSON<StartupDashboard>("/api/dashboard");
        return response?.success ? { user: auth.user_id ?? auth.username, tenant: auth.tenant_id, response } : null;
      });
    }
  }
}
