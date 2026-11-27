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
}

interface PreviewSource {
  source_asset?: string;
  external_username?: string;
}

export function filtersForMode(filters: DistributionFilters, mode: string): DistributionFilters {
  if (mode !== "native") return filters;
  const result = { ...filters };
  delete result.replacements;
  delete result.footer;
  delete result.source_link;
  return result;
}

export async function previewDistributionFilters(community: string, mode: string, filters: DistributionFilters, samples: FilterSample[], source: PreviewSource) {
  const path = "/v1/communities/" + encodeURIComponent(community) + "/forwarding/rules/preview";
  const response = await api.post<{ data: FilterPreview }>(path, { mode, filters: filtersForMode(filters, mode), samples, ...source });
  return response.data.data;
}
