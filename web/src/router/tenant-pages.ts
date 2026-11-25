// Routes whose data comes entirely from the tenant-scoped platform APIs.
const tenantPages = new Set(["/communities", "/userbot", "/ai/models", "/billing", "/team", "/admin/pricing", "/admin/invites", "/admin/tenants", "/admin/telegram"]);

export function isTenantPage(path: string) {
  return tenantPages.has(path.endsWith("/") ? path.slice(0, -1) : path);
}
