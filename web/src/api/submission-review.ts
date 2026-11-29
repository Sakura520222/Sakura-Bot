import api from "./client";
import type { ManagedChat } from "./onboarding";

export type ReviewDecision = "approve" | "approve_with_signature" | "reject";
export type SubmissionStatus = "pending" | "approved" | "published" | "rejected";

export interface SubmissionReviewItem {
  id: number;
  title: string;
  content: string;
  submitter_name: string;
  target_channel: string;
  telegram_chat_id?: number;
  status: SubmissionStatus;
  is_anonymous: boolean;
  signature_forced: boolean;
  media_count: number;
  review_revision: number;
  created_at?: string;
  reviewed_at?: string;
}

interface SubmissionQueue {
  items: SubmissionReviewItem[];
  total: number;
  channels: ManagedChat[] | null;
  can_publish: boolean;
}

const path = (community: string) => "/v1/communities/" + encodeURIComponent(community) + "/submissions";

export async function listSubmissions(community: string, status: string, offset: number, signal: AbortSignal) {
  const result = await api.get<{ data: SubmissionQueue }>(path(community), { params: { status, offset }, signal });
  return result.data.data;
}

export async function getSubmission(community: string, id: number, signal: AbortSignal) {
  const result = await api.get<{ data: SubmissionReviewItem }>(path(community) + "/" + id, { signal });
  return result.data.data;
}

export async function reviewSubmission(community: string, item: SubmissionReviewItem, decision: ReviewDecision) {
  const result = await api.post<{ data: SubmissionReviewItem }>(path(community) + "/" + item.id + "/review", {
    revision: item.review_revision, decision,
  });
  return result.data.data;
}

export async function getSubmissionMedia(community: string, id: number, index: number, signal: AbortSignal) {
  const result = await api.get<Blob>(path(community) + "/" + id + "/media/" + index, { responseType: "blob", signal });
  return result.data;
}
