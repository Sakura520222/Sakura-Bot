import { isAxiosError } from "axios";
import apiClient from "./client";
import type { PlatformModelPrice, TenantCompletion } from "./billing";

export interface Community {
  id: string;
  name: string;
  slug: string;
  locale: string;
  telegram_admin_sync_policy: "sync_moderator" | "strict_webui_only";
}

export interface ManagedChat {
  id: string;
  telegram_chat_id: number;
  chat_type: "group" | "supergroup" | "channel";
  title: string;
  username?: string;
  enabled?: boolean;
}

export interface BindChallenge {
  token: string;
  deep_link: string;
  expires_at: string;
}

export interface ManagedChatTakeover {
  id: string;
  title: string;
  telegram_chat_id: string;
  created_at: string;
  direction: "incoming" | "outgoing";
  status: "pending" | "released" | "bound" | "superseded";
}

export interface ManagedChatPermissions {
  missing: string[];
  grant_url: string;
}

export interface KnowledgeArchiveState {
  enabled: boolean;
  enabled_since: number;
  revision: number;
}

interface V1Result<T> {
  code: string;
  data: T;
}

function communityPath(id: string) {
  return `/v1/communities/${encodeURIComponent(id)}`;
}

export async function listCommunities() {
  const { data } = await apiClient.get<V1Result<{ items: Community[]; can_bind_chats: boolean; community_roles?: Record<string,string>; custom_bots?: {id: string; username: string}[] | null; media_available?: boolean; hosted_assistant_available?: boolean; managed_guard_available?: boolean }>>("/v1/communities");
  return data.data;
}

export async function listManagedChats(id: string, signal: AbortSignal) {
  const { data } = await apiClient.get<V1Result<{ items: ManagedChat[] }>>(`${communityPath(id)}/managed-chats`, { signal });
  return data.data.items;
}

export async function createBindChallenge(id: string, account = "") {
  const { data } = await apiClient.post<V1Result<BindChallenge>>(`${communityPath(id)}/bind-challenges`, account ? { account_id: account } : {});
  return data.data;
}

export async function verifyBindChallenge(id: string, token: string, account = "") {
  const { data } = await apiClient.post<V1Result<ManagedChat>>(`${communityPath(id)}/managed-chats/verify`, account ? { token, account_id: account } : { token });
  return data.data;
}

export async function listManagedChatTakeovers(id: string, page: number, signal: AbortSignal) {
  const { data } = await apiClient.get<V1Result<{ items?: ManagedChatTakeover[] | null; next_page?: number | null }>>(
    `${communityPath(id)}/managed-chats/takeovers`, { params: { page }, signal },
  );
  return { items: data.data.items ?? [], nextPage: data.data.next_page === page + 1 ? data.data.next_page : null };
}

export async function requestManagedChatTakeover(id: string, token: string, account: string) {
  const { data } = await apiClient.post<V1Result<ManagedChatTakeover>>(
    `${communityPath(id)}/managed-chats/takeovers`, account ? { token, account_id: account } : { token },
  );
  return data.data;
}

export async function getManagedChatPermissions(community: string, asset: string) {
  const { data } = await apiClient.get<V1Result<ManagedChatPermissions>>(
    `${communityPath(community)}/managed-chats/${encodeURIComponent(asset)}/permissions`,
  );
  return data.data;
}

export async function removeManagedChat(community: string, asset: string) {
  await apiClient.delete(`${communityPath(community)}/managed-chats/${encodeURIComponent(asset)}`);
}

function knowledgeArchivePath(community: string, asset: string) {
  return `${communityPath(community)}/managed-chats/${encodeURIComponent(asset)}/knowledge/archive`;
}

export interface ArchiveIndexSettings {
  enabled: boolean;
  credential_id: string;
  embedding: { model: string; dimension: number };
}

export interface ArchiveIndexState extends ArchiveIndexSettings {
  default_embedding: ArchiveIndexSettings["embedding"];
  allow_default: boolean;
  indexed_revision: number;
  retrying: boolean;
}

export async function getArchiveIndex(community: string, asset: string, signal: AbortSignal) {
  const { data } = await apiClient.get<V1Result<ArchiveIndexState>>(`${knowledgeArchivePath(community, asset)}/index`, { signal });
  return data.data;
}

export async function setArchiveIndex(community: string, asset: string, settings: ArchiveIndexSettings) {
  const { data } = await apiClient.put<V1Result<ArchiveIndexState>>(`${knowledgeArchivePath(community, asset)}/index`, settings);
  return data.data;
}

export interface ArchiveHit { message_id: number; text: string }

export async function searchArchive(community: string, asset: string, query: string, signal: AbortSignal) {
  const { data } = await apiClient.post<V1Result<{ items: ArchiveHit[] }>>(`${knowledgeArchivePath(community, asset)}/search`, { query }, { signal });
  return data.data.items;
}

export async function getKnowledgeArchive(community: string, asset: string, signal: AbortSignal) {
  const { data } = await apiClient.get<V1Result<KnowledgeArchiveState>>(knowledgeArchivePath(community, asset), { signal });
  return data.data;
}

export interface ChannelAISettings {
  version: string;
  summary_enabled: boolean;
  assistant_enabled: boolean;
  model: string;
  credential_id?: string;
}

export interface ChannelAIState extends ChannelAISettings {
  archive_enabled: boolean;
  byok: boolean;
  can_manage: boolean;
  platform_price: PlatformModelPrice | null;
}

export interface ChannelAIAnswer {
  completion: TenantCompletion;
  sources: {message_id: number; published_at: number; url?: string}[];
  retrieval: "recent" | "keyword_recent" | "semantic";
}

export async function getChannelAI(community: string,asset: string,signal: AbortSignal) {
  const {data} = await apiClient.get<V1Result<ChannelAIState>>(knowledgeArchivePath(community,asset)+"/ai",{signal});
  return data.data;
}

export async function saveChannelAI(community: string,asset: string,input: ChannelAISettings,signal: AbortSignal) {
  const {data} = await apiClient.put<V1Result<ChannelAIState>>(knowledgeArchivePath(community,asset)+"/ai",input,{signal});
  return data.data;
}

export async function runChannelAI(community: string,asset: string,operation: "summary" | "question",
    input: {version: string; price_version?: string; question?: string; limit?: number},key: string,signal: AbortSignal) {
  const {data} = await apiClient.post<V1Result<ChannelAIAnswer>>(`${knowledgeArchivePath(community,asset)}/ai/${operation}`,
    input,{signal,timeout:0,headers:{"Idempotency-Key":key}});
  return data.data;
}

export async function saveKnowledgeArchive(community: string, asset: string, enabled: boolean) {
  const { data } = await apiClient.put<V1Result<KnowledgeArchiveState>>(knowledgeArchivePath(community, asset), { enabled });
  return data.data;
}

export function bindingPermissions(error: unknown): ManagedChatPermissions | null {
  if (!isAxiosError(error) || error.response?.data?.code !== "BOT_RIGHTS_REQUIRED") return null;
  const params = error.response.data.params;
  return { missing: (params?.missing ?? "").split(",").filter(Boolean), grant_url: params?.grant_url ?? "" };
}

export function bindingErrorKey(error: unknown) {
  const code = isAxiosError(error) ? error.response?.data?.code : undefined;
  switch (code) {
    case "BIND_RECEIPT_REQUIRED": return "onboarding.error.pending";
    case "CHAT_ADMIN_REQUIRED": return "onboarding.error.admin";
    case "BOT_NOT_READY": return "onboarding.error.bot";
    case "BOT_RIGHTS_REQUIRED": return "onboarding.permissions.missing";
    case "CHAT_ALREADY_BOUND": return "onboarding.error.bound";
    case "CHAT_CREATOR_REQUIRED": return "onboarding.takeover.creator_required";
    case "CHAT_TAKEOVER_IDENTITY_REQUIRED": return "onboarding.takeover.identity_required";
    case "CHAT_TAKEOVER_NOT_AVAILABLE": return "onboarding.takeover.unavailable";
    case "INVALID_BIND_CHALLENGE": return "onboarding.error.expired";
    case "INVALID_BIND_CHAT": return "onboarding.error.chat";
    case "ONBOARDING_UNAVAILABLE": return "onboarding.error.unavailable";
    default: return "onboarding.error.generic";
  }
}
