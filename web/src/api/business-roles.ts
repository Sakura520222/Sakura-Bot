import { onMounted, onBeforeUnmount, ref, watch, type Ref } from "vue";
import api from "./client";
import { useAuthSession } from "./auth";
export interface BusinessRole {
  id: string;
  name: string;
  permissions: string[];
  enabled: boolean;
  version: number;
}
export interface BusinessGrant {
  id: string;
  role_id: string;
  user_id: string;
  community_id: string;
  expires_at_ms: number;
  version: number;
  state: string;
}
export interface BusinessEvent {
  id: string;
  actor_id: string;
  action: string;
  role_id: string;
  grant_id: string;
  user_id: string;
  community_id: string;
  details: {
    name?: string;
    permissions?: string[];
    expires_at_ms?: number;
    version: number;
  };
  at_ms: number;
}
export interface BusinessRoles {
  catalog: string[];
  roles: BusinessRole[];
  grants: BusinessGrant[];
  events: BusinessEvent[];
}
export async function businessOverview() {
  return (await api.get<{ data: BusinessRoles }>("/v1/team/business-roles"))
    .data.data;
}
export async function updateBusiness(
  method: "post" | "put" | "delete",
  path: string,
  data: unknown,
) {
  return (await api.request({ method, url: "/v1/team/" + path, data })).data
    .data;
}
export function useBusinessPermissions(cid: Ref<string>) {
  const { session } = useAuthSession();
  const permissions = ref<string[]>([]);
  let seq = 0,
    timer: ReturnType<typeof setInterval> | undefined;
  async function refresh() {
    const n = ++seq,
      id = cid.value;
    if (!id || !session.value?.business_roles_available) {
      permissions.value = [];
      return;
    }
    try {
      const res = await api.get<{ data: string[] }>(
        "/v1/communities/" + encodeURIComponent(id) + "/business-permissions",
      );
      if (n === seq) permissions.value = res.data.data || [];
    } catch {
      if (n === seq) permissions.value = [];
    }
  }
  function visible() {
    if (!document.hidden) void refresh();
  }
  watch(
    [cid, () => session.value?.tenant_id],
    () => {
      permissions.value = [];
      void refresh();
    },
    { immediate: true },
  );
  onMounted(() => {
    document.addEventListener("visibilitychange", visible);
    window.addEventListener("sakura-business-roles", visible);
    timer = setInterval(visible, 30000);
  });
  onBeforeUnmount(() => {
    seq++;
    clearInterval(timer);
    document.removeEventListener("visibilitychange", visible);
    window.removeEventListener("sakura-business-roles", visible);
  });
  return permissions;
}

export function businessError(cause: unknown): string {
  const code = (cause as { response?: { data?: { code?: string } } })?.response
    ?.data?.code;
  switch (code) {
    case "BUSINESS_ROLE_DENIED":
      return "roles.denied";
    case "BUSINESS_ROLE_INPUT":
      return "roles.invalid";
    case "BUSINESS_ROLE_MISSING":
      return "roles.missing";
    case "BUSINESS_ROLE_CHANGED":
      return "roles.changed";
    default:
      return "roles.error";
  }
}
