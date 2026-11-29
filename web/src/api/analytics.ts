import api from "./client";

export interface ActivityCounts {
  archived_messages: number;
  summaries: number;
  delivered: number;
  intercepted: number;
}

export interface ActivityReport {
  communities: { id: string; name: string }[];
  community_id: string;
  days: number;
  from: string;
  through: string;
  total: ActivityCounts;
  daily: (ActivityCounts & { date: string })[];
  by_community: (ActivityCounts & { community_id: string })[];
}

export async function getActivityReport(communityID: string, days: number, signal: AbortSignal) {
  const { data } = await api.get<{ data: ActivityReport }>("/v1/analytics", {
    params: { days, community_id: communityID || undefined },
    signal,
  });
  return data.data;
}
