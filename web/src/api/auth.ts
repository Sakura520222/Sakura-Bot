import { readonly, ref } from "vue";
import apiClient, { setDisplayedTenant } from "./client";
import { discardStartup, takeStartupSession } from "./startup";

export interface AuthSessionData {
  authenticated: boolean;
  can_refresh?: boolean;
  user_id?: string;
  username?: string;
  display_name?: string;
  tenant_id?: string;
  community_id?: string;
  roles?: string[];
  is_platform_owner?: boolean;
  legacy_admin_access?: boolean;
  original_wiki_admin_access?:boolean;
  csrf_token?: string;
  https: boolean;
  deploy_mode: string;
  dev_mode: boolean;
  local_auth_ready: boolean;
  needs_local_setup: boolean;
  local_setup_available?: boolean;
  tenant_closing?: boolean;
  tenant_lifecycle_available?: boolean;
  break_glass_available?: boolean;
  break_glass_operator?: boolean;
  legacy_token_auth: boolean;
  public_registration?: boolean;
  can_confirm_channel_mappings?: boolean;
  business_roles_available?: boolean;
  wiki_spaces_available?: boolean;
  telegram_oidc_ready?: boolean;
  telegram_link_available?: boolean;
}

interface V1Envelope<T> {
  code: string;
  message?: string;
  data?: T;
  request_id?: string;
}

const sessionState = ref<AuthSessionData | null>(null);
let inflight: Promise<AuthSessionData> | null = null;

export async function fetchSession(force = false, options: { startup?: boolean } = {}): Promise<AuthSessionData> {
  if (!force && sessionState.value !== null) {
    return sessionState.value;
  }
  if (!force && inflight) {
    return inflight;
  }
  const prefetched = !force || options.startup ? takeStartupSession() : null;
  if (force && !prefetched) discardStartup();
  const fetchCurrent = () => apiClient.get<V1Envelope<AuthSessionData>>("/v1/auth/session").then((response) => response.data);
  const load = prefetched ? prefetched.then((response) => response?.data ? response : fetchCurrent()) : fetchCurrent();
  const request: Promise<AuthSessionData> = load
    .then((res) => {
      const data: AuthSessionData = res?.data ?? {
        authenticated: false,
        https: false,
        deploy_mode: "self_hosted",
        dev_mode: false,
        local_auth_ready: false,
        needs_local_setup: false,
        legacy_token_auth: false,
      };
      if (inflight === request) {
        if (res?.data?.legacy_token_auth === false) {
          localStorage.removeItem("sakura_bot_token");
        }
        sessionState.value = data;
        setDisplayedTenant(data.tenant_id);
      }
      return data;
    })
    .finally(() => {
      if (inflight === request) inflight = null;
    });
  inflight = request;
  return request;
}

export function clearCachedSession() {
  sessionState.value = null;
  inflight = null;
  discardStartup();
}

export async function setupLocalAdmin(payload: {
  username: string;
  display_name?: string;
  password: string;
  setup_token: string;
}): Promise<V1Envelope<Record<string, unknown>>> {
  const res = await apiClient.post<V1Envelope<Record<string, unknown>>>("/v1/auth/setup", payload);
  localStorage.removeItem("sakura_bot_token");
  clearCachedSession();
  return res.data;
}

export async function loginV1(payload: {
  username?: string;
  password?: string;
  token?: string;
}): Promise<V1Envelope<Record<string, unknown>>> {
  const res = await apiClient.post<V1Envelope<Record<string, unknown>>>("/v1/auth/login", payload);
  localStorage.removeItem("sakura_bot_token");
  clearCachedSession();
  return res.data;
}

export async function registerWithInviteV1(payload: {
  invite_code: string;
  username: string;
  display_name?: string;
  password: string;
  tenant_name?: string;
  locale?: string;
}): Promise<V1Envelope<Record<string, unknown>>> {
  const res = await apiClient.post<V1Envelope<Record<string, unknown>>>("/v1/auth/register", payload);
  localStorage.removeItem("sakura_bot_token");
  clearCachedSession();
  return res.data;
}

export async function startTelegramAuth(link: boolean, credential = "", wikiProposal?: string) {
  const res = await apiClient.post<V1Envelope<{ authorization_url: string }>>(
    link ? "/v1/auth/telegram/link" : "/v1/auth/telegram/start",
    link ? { password: credential } : { invite_code: credential.trim(), wiki_proposal: wikiProposal },
  );
  const url = res.data.data?.authorization_url;
  if (!url) throw new Error("Missing Telegram authorization URL");
  window.location.assign(url);
}

export async function refreshSessionV1(): Promise<V1Envelope<Record<string, unknown>>> {
  const res = await apiClient.post<V1Envelope<Record<string, unknown>>>("/v1/auth/refresh");
  clearCachedSession();
  return res.data;
}

export async function logoutV1(): Promise<void> {
  try {
    await apiClient.post("/v1/auth/logout");
  } finally {
    localStorage.removeItem("sakura_bot_token");
    setDisplayedTenant();
    clearCachedSession();
  }
}

export async function logoutAllV1(): Promise<void> {
  try {
    await apiClient.post("/v1/auth/logout-all");
  } finally {
    localStorage.removeItem("sakura_bot_token");
    setDisplayedTenant();
    clearCachedSession();
  }
}

export function useAuthSession() {
  return {
    session: readonly(sessionState),
    fetchSession,
    clearCachedSession,
  };
}
