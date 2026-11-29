// Routes whose data comes entirely from the tenant-scoped platform APIs.
const tenantPages = new Set(["/stats", "/knowledge/spaces", "/communities", "/admin/break-glass", "/integrations", "/workflows", "/forwarding", "/publishing", "/submissions", "/userbot", "/ai/models", "/billing", "/team", "/admin/pricing", "/admin/invites", "/admin/tenants", "/admin/operations", "/admin/telegram"]);

export function isTenantPage(path: string) {
  const normalized=path.endsWith("/") ? path.slice(0,-1) : path;
  if(normalized==="/automation/agents")return true;
  return tenantPages.has(normalized) || normalized==="/ai/shared" || normalized==="/admin/shared-knowledge";
}
