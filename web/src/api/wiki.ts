import apiClient from "./client";

export interface WikiRequestProgress {
  id: string;
  stage: string;
  model: string;
  sources: number;
  started_at: string;
  received_chars: number;
  output_chars: number;
  output_limit: number;
  state: string;
}
export interface WikiJob {
  id: string;
  kind: string;
  status: string;
  phase: string;
  created_at: string;
  updated_at: string;
  next_attempt?: string;
  attempts: number;
  error_code?: string;
  progress: {
    [key: string]: unknown;
    activity?: string;
    stage?: string;
    error_detail?: string;
    stale_evidence_status?: "repairing" | "blocked";
    review_complete?: boolean;
    review_skipped?: boolean;
    processed_albums?: number;
    album_total?: number;
    album_rejections?: number;
    review_version?: string;
    review_fallback?: boolean;
    review_rejections?: number;
    reviewed_pages?: number;
    review_total?: number;
    published?: boolean;
    active_requests?: Record<string, WikiRequestProgress>;
    generation_failures?: {
      source_id: string;
      chunk_id: string;
      message_id?: number;
      url?: string;
      model: string;
      reason: string;
    }[];
    events?: { time: string; text: string }[];
  };
}

export interface Coverage {
  status: string;
  reason?: string;
  enumerated?: number;
  indexed?: number;
  excluded?: number;
  estimated_total?: number;
  earliest?: string;
  latest?: string;
  failures?: number;
  updated_at?: string;
}
export interface WikiCard {
  id: string;
  slug: string;
  title: string;
  kind: string;
  topic: string;
  channel_id: string;
  channel_title: string;
  channel_username?: string;
  excerpt: string;
  evidence_count: number;
  updated_at: string;
  url: string;
  revision_id: string;
  publication_id: string;
}
export interface WikiChannel {
  id: string;
  title: string;
  username: string;
  coverage: Coverage;
  updated_at: string;
  publication_id: string;
  page_count: number;
  pages?: WikiCard[];
  columns?: string[];
  cover_url?: string;
  description?: string;
  topics?: string[];
}

/** 频道头像地址（后端按 CHANNEL_VISIBLE 把关，非公开/无照片返回 404，前端回退首字块） */
export function avatarUrl(channelId: string): string {
  return `/api/public/wiki/channels/${encodeURIComponent(channelId)}/avatar`;
}
export interface Evidence {
  source_id: string;
  quote?: string;
  url?: string;
  start: number;
  end: number;
}
export interface Claim {
  key: string;
  text: string;
  status: string;
  confidence: number;
  occurred_at?: string;
  valid_until?: string;
  source_created_at: string;
  evidence: Evidence[];
  fact_check?: { status: string; checked_at?: string | null; sources: { title: string; url: string }[] };
  community_notes?: WikiAnnotation[];
  title?: string;
  url?: string;
}
export interface WikiAnnotation {
  kind: string;
  text: string;
  sources: string[];
  excerpt?: string;
  excerpt_occurrence?: number;
  contributor?: { id: string; display_name: string; username?: string | null; avatar: boolean };
}
export interface WikiArticle extends WikiCard {
  album_links?: { message_id: number; url: string }[];
  sources?: WikiReferences["sources"];
  current_revision_id?: string;
  verified_at: string;
  claims: Claim[];
  title_notes?: WikiAnnotation[];
  proposals_enabled?: boolean;
  annotations_enabled?: boolean;
  history_total?: number;
}
export interface WikiRevisionComparison {
  before: { id: string; created_at: string };
  after: { id: string; created_at: string };
  changes: { before: string | null; after: string | null }[];
  truncated: boolean;
}
export interface WikiReferences {
  revision_id: string;
  current_revision_id?: string;
  publication_id: string;
  sources: { id: string; type: string; created_at: string; url?: string }[];
  history: { revision_id: string; created_at: string }[];
  /** 来源/修订在服务端封顶后的真实总数（来源上限 500、修订上限 50） */
  sources_total?: number;
  history_total?: number;
}
export interface WikiBatch<T> {
  items: T[];
  has_more: boolean;
  next_cursor: string | null;
  terms?: string[];
}
export interface WikiEvent extends Claim {
  event_id: string;
  url: string;
  title: string;
}
export interface WikiNode {
  id: string;
  title: string;
  kind: string;
  topic: string;
  url: string;
  publication_id: string;
}
export interface WikiEdge {
  id: string;
  source: string;
  target: string;
  kind: string;
  confidence: number;
  evidence_count: number;
}
export interface WikiGraph {
  nodes: WikiNode[];
  edges: WikiEdge[];
  publication_id: string;
  limit: number;
  truncated: boolean;
  next_cursor?: string | null;
}
export interface WikiProfile {
  title?: string;
  narrative?: { description?: string; style?: string; limitations?: string };
  topic_trends?: { topic: string; month: string; message_count: number }[];
  statistics: {
    message_count: number;
    avg_message_length: number;
    earliest?: string;
    latest?: string;
  };
  hours_utc: { hour: number; count: number }[];
  months: { month: string; count: number }[];
  topics: { topic: string; message_count: number }[];
  coverage: Coverage;
  publication_id: string;
  as_of: string;
}

async function requestWiki<T>(url: string, signal?: AbortSignal): Promise<T> {
  const response = await fetch(url, { signal, credentials: "omit", cache: "no-cache" });
  if (!response.ok)
    throw Object.assign(new Error(
      response.status === 404
        ? "内容不存在、已撤回或尚未公开。"
        : response.status === 429
          ? "访问较频繁，请稍后再试。"
          : response.status === 503
            ? "Wiki 服务未就绪。"
            : response.status === 400
              ? "列表已更新，请从头加载。"
              : `Wiki 请求失败（HTTP ${response.status}）。`,
    ), { status: response.status });
  return response.json() as Promise<T>;
}

export async function publicWiki<T>(
  path: string,
  params: Record<string, unknown> = {},
  signal?: AbortSignal,
): Promise<T> {
  const query = new URLSearchParams();
  for (const [key, value] of Object.entries(params))
    if (value !== undefined && value !== null && value !== "")
      query.set(key, String(value));
  const suffix = query.toString();
  // 15s 超时：挂起的连接不应把视图钉在加载态（与调用方的 signal 合并）
  const timeout = AbortSignal.timeout(15000);
  return requestWiki<T>(
    `/api/public/wiki${path}${suffix ? `?${suffix}` : ""}`,
    signal ? AbortSignal.any([signal, timeout]) : timeout,
  );
}

/** SWR 数据层使用：按完整 URL 请求（URL 同时是缓存键），超时与错误映射同 publicWiki */
export function publicWikiUrl<T>(url: string, signal?: AbortSignal): Promise<T> {
  return requestWiki<T>(
    url,
    signal ? AbortSignal.any([signal, AbortSignal.timeout(15000)]) : AbortSignal.timeout(15000),
  );
}

export interface PublicChannelMessage {
  title: string;
  excerpt: string;
  url: string;
  published_at: number;
}

export interface PublicChannelMessageSearch {
  items: PublicChannelMessage[];
  partial: boolean;
}

export const publicChannelSearchQueryLimit = 120;

export function searchPublicChannelMessages(query: string, signal: AbortSignal) {
  const params = new URLSearchParams({ q: query });
  return publicWikiUrl<PublicChannelMessageSearch>(`/api/public/channel-index/search?${params}`, signal);
}

export async function wikiAdmin<T>(
  path: string,
  method = "GET",
  data?: unknown,
  options: { timeout?: number; headers?: Record<string, string> } = {},
): Promise<T> {
  return (
    await apiClient.request<T>({
      url: `/wiki/admin${path}`,
      method,
      data,
      ...options,
    })
  ).data;
}

export function formatDate(value?: string) {
  return value
    ? new Date(
        value.endsWith("Z") || /[+-]\d\d:\d\d$/.test(value)
          ? value
          : `${value}Z`,
      ).toLocaleString("zh-CN", { dateStyle: "medium", timeStyle: "short" })
    : "尚无记录";
}
export const kindLabels: Record<string, string> = {
  Topic: "主题",
  Entity: "实体",
  Event: "事件",
  Claim: "观点",
  FAQ: "问答",
  Procedure: "步骤",
};
export const statusLabels: Record<string, string> = {
  current: "当前有效",
  uncertain: "尚待证实",
  disputed: "存在分歧",
  superseded: "已过时",
};
