import { isAxiosError } from "axios";
import apiClient from "./client";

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
}

export interface BindChallenge {
  token: string;
  deep_link: string;
  expires_at: string;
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
  const { data } = await apiClient.get<V1Result<{ items: Community[]; can_bind_chats: boolean; community_roles?: Record<string,string> }>>("/v1/communities");
  return data.data;
}

export async function listManagedChats(id: string, signal: AbortSignal) {
  const { data } = await apiClient.get<V1Result<{ items: ManagedChat[] }>>(`${communityPath(id)}/managed-chats`, { signal });
  return data.data.items;
}

export async function createBindChallenge(id: string) {
  const { data } = await apiClient.post<V1Result<BindChallenge>>(`${communityPath(id)}/bind-challenges`, {});
  return data.data;
}

export async function verifyBindChallenge(id: string, token: string) {
  const { data } = await apiClient.post<V1Result<ManagedChat>>(`${communityPath(id)}/managed-chats/verify`, { token });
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
    case "INVALID_BIND_CHALLENGE": return "onboarding.error.expired";
    case "INVALID_BIND_CHAT": return "onboarding.error.chat";
    case "ONBOARDING_UNAVAILABLE": return "onboarding.error.unavailable";
    default: return "onboarding.error.generic";
  }
}
