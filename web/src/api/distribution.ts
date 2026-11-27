import api from "./client";

export interface DistributionFilters {
  forward_original_only?: boolean;
  keywords?: string[];
  blacklist?: string[];
  patterns?: string[];
  blacklist_patterns?: string[];
  output_blacklist_patterns?: string[];
  media_kinds?: string[];
  max_media_bytes?: number;
}

export interface FilterSample {
  text: string;
  kind: string;
  size_bytes?: number;
  forwarded?: boolean;
  output_text?: string;
}

export interface FilterPreview {
  result: "allowed" | "blocked" | "awaiting_output";
  reason?: string;
}

export async function previewDistributionFilters(community: string, mode: string, filters: DistributionFilters, samples: FilterSample[]) {
  const path = "/v1/communities/" + encodeURIComponent(community) + "/forwarding/rules/preview";
  const response = await api.post<{ data: FilterPreview }>(path, { mode, filters, samples });
  return response.data.data;
}
