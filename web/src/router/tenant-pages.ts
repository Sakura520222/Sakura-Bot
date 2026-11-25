// Routes whose data comes entirely from the tenant-scoped platform APIs.
const tenantPages = new Set(["/communities", "/workflows", "/forwarding", "/userbot", "/ai/models", "/billing", "/team", "/admin/pricing", "/admin/invites", "/admin/tenants", "/admin/telegram"]);

export function isTenantPage(path: string) {
  const normalized=path.endsWith("/") ? path.slice(0,-1) : path;
  return tenantPages.has(normalized) || normalized==="/ai/shared" || normalized==="/admin/shared-knowledge";
}
