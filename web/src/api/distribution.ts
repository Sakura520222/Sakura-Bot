import type { TelegramTextEntity } from "@/utils/telegramText";
import api from "./client";

export interface TextReplacement {
  pattern: string;
  replacement: string;
}

export interface DistributionFilters {
  forward_original_only?: boolean;
  keywords?: string[];
  blacklist?: string[];
  patterns?: string[];
  blacklist_patterns?: string[];
  output_blacklist_patterns?: string[];
  media_kinds?: string[];
  max_media_bytes?: number;
  replacements?: TextReplacement[];
  footer?: string;
  source_link?: boolean;
  require_review?: boolean;
}

export interface FilterSample {
  text: string;
  kind: string;
  size_bytes?: number;
  forwarded?: boolean;
  message_id?: number;
  output_text?: string;
}

export interface FilterPreview {
  result: "allowed" | "blocked" | "awaiting_output";
  reason?: string;
  output?: string[];
  output_entities?: (TelegramTextEntity[] | null)[];
  review_required?: boolean;
}

export interface DeliveryReview {
  id: string;
  rule_id: string;
  target_asset: string;
  mode: string;
  created_at_ms: number;
  items: {
    source_message_id: number;
    target_message_id?: number;
    text: string;
    kind: string;
    source_link?: string;
  }[];
}

interface DeliveryReviewPage {
  items: DeliveryReview[];
  next_cursor?: string;
}

function reviewsPath(community: string) {
  return "/v1/communities/" + encodeURIComponent(community) + "/forwarding/reviews";
}

export async function listDeliveryReviews(community: string, after: string | undefined, signal: AbortSignal) {
  const response = await api.get<{ data: DeliveryReviewPage }>(reviewsPath(community), { params: { after }, signal });
  return response.data.data;
}

export async function decideDeliveryReview(community: string, id: string, decision: "approve" | "reject", signal: AbortSignal) {
  await api.post(reviewsPath(community) + "/" + encodeURIComponent(id) + "/decision", { decision }, { signal });
}

interface PreviewRoute {
  source_asset?: string;
  external_username?: string;
  target_asset?: string;
}

export function filtersForMode(filters: DistributionFilters, mode: string): DistributionFilters {
  if (mode !== "native") return filters;
  const result = { ...filters };
  delete result.replacements;
  delete result.footer;
  delete result.source_link;
  return result;
}

export async function previewDistributionFilters(community: string, mode: string, filters: DistributionFilters, samples: FilterSample[], route: PreviewRoute) {
  const path = "/v1/communities/" + encodeURIComponent(community) + "/forwarding/rules/preview";
  const response = await api.post<{ data: FilterPreview }>(path, { mode, filters: filtersForMode(filters, mode), samples, ...route });
  return response.data.data;
}
