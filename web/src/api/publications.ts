import api from "./client";

export interface PublicationDraft {
  asset_id: string;
  markdown: string;
  publish_at: number;
}

export interface ScheduledPublication extends PublicationDraft {
  id: string;
  community_id: string;
  revision: number;
  state: "scheduled" | "sending" | "published" | "cancelled" | "failed" | "unknown";
  telegram_message_id?: number;
  result_code?: string;
}

export interface PublicationEntity {
  type: string;
  offset: number;
  length: number;
  url?: string;
}

export interface PublicationPreview {
  text: string;
  entities: PublicationEntity[];
}

export interface PublicationChannel {
  id: string;
  telegram_chat_id: string;
  title: string;
  username: string;
}

interface PublicationPage {
  items: ScheduledPublication[];
  channels: PublicationChannel[];
  total: number;
}

const path = (community: string) => "/v1/communities/" + encodeURIComponent(community) + "/publications";

export async function listPublications(community: string, offset: number, signal: AbortSignal) {
  const response = await api.get<{ data: PublicationPage }>(path(community), { params: { offset }, signal });
  return response.data.data;
}

export async function previewPublication(community: string, markdown: string) {
  const response = await api.post<{ data: PublicationPreview }>(path(community) + "/preview", { markdown });
  return response.data.data;
}

export async function savePublication(community: string, draft: PublicationDraft, key: string, original?: ScheduledPublication) {
  if (original) {
    return api.put(path(community) + "/" + encodeURIComponent(original.id), { ...draft, revision: original.revision });
  }
  return api.post(path(community), { ...draft, client_key: key });
}

export async function cancelPublication(community: string, original: ScheduledPublication) {
  return api.post(path(community) + "/" + encodeURIComponent(original.id) + "/cancel", { revision: original.revision });
}
