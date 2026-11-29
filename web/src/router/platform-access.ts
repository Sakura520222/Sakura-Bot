import type { AuthSessionData } from "../api/auth";

type PlatformAccess = "owner" | "legacy-owner" | "mappings" | "support";
type PlatformSession = Pick<AuthSessionData,
  "authenticated" | "is_platform_owner" | "legacy_admin_access" | "can_confirm_channel_mappings" | "break_glass_operator"
>;

declare module "vue-router" {
  interface RouteMeta {
    platformAccess?: PlatformAccess;
  }
}

export function canAccessPlatformPage(
  access: PlatformAccess | undefined,
  session: PlatformSession | null,
): boolean {
  if (!session?.authenticated) return false;
  switch (access) {
    case "owner":
      return session.is_platform_owner === true;
    case "legacy-owner":
      return session.is_platform_owner === true && session.legacy_admin_access !== false;
    case "mappings":
      return session.is_platform_owner === true || session.can_confirm_channel_mappings === true;
    case "support":
      return session.break_glass_operator === true;
    default:
      return false;
  }
}

export function platformStartPath(session: PlatformSession | null) {
  if (canAccessPlatformPage("legacy-owner", session)) return "/admin/runtime";
  if (canAccessPlatformPage("mappings", session)) return "/admin/operations";
  if (canAccessPlatformPage("support", session)) return "/admin/break-glass";
  return undefined;
}

export function workspaceStartPath(session: PlatformSession | null) {
  return session?.legacy_admin_access === false ? "/communities" : "/";
}
