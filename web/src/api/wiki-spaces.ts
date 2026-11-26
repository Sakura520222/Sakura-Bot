import api from "./client";
import { domainSession } from "./wiki-domain";

export interface WikiSpace {
  id: string;
  community_id: string;
  slug: string;
  name: string;
  current: string;
  public_current: string;
  enabled: boolean;
  version: number;
}
export interface Grant {
  asset_id: string;
  public: boolean;
  enabled: boolean;
  version: number;
}
export interface Evidence {
  asset_id: string;
  message_id: number;
  revision: number;
  grant_version: number;
  source_epoch: number;
  text?: string;
  excerpt?: string;
}
export interface GraphItem {
  kind: "relation" | "event";
  label: string;
  evidence: number;
  target?: string;
  date?: string;
}
export interface Revision {
  id: string;
  slug: string;
  title: string;
  markdown: string;
  status: string;
  author_id: string;
  reviewer_id: string;
  evidence: Evidence[] | null;
  links: string[] | null;
  graph?: GraphItem[];
}
export interface Publication {
  id: string;
  previous: string;
  action: string;
  created_at: number;
}
export interface PageLink {
  slug: string;
  title: string;
}
export interface ReaderIndex {
  slug: string;
  name: string;
  pages: PageLink[];
}
export interface Article extends PageLink {
  markdown: string;
  links: string[];
  citations: { label: string; anchor: string; excerpt?: string }[];
}
export interface Graph {
  nodes: PageLink[];
  edges: { from: string; to: string; label?: string; evidence?: number }[];
  topic?: {
    slug: string;
    channels: {
      citations: { number: number; published_at: number; excerpt?: string }[];
    }[];
    events: GraphItem[];
  };
}
export function spacesURL(cid: string, id?: string) {
  return (
    "/v1/communities/" +
    encodeURIComponent(cid) +
    "/wiki-spaces" +
    (id ? "/" + encodeURIComponent(id) : "")
  );
}
export async function spaceGet<T>(path: string) {
  return (await api.get<{ data: T }>(path)).data.data;
}
export async function spaceWrite<T>(
  method: "post" | "put" | "delete",
  path: string,
  body: unknown,
  key?: string,
) {
  return (
    await api.request<{ data: T }>({
      method,
      url: path,
      data: body,
      headers: key ? { "Idempotency-Key": key } : undefined,
    })
  ).data.data;
}
export async function readSpace<T>(
  base: string,
  suffix: string,
  signal?: AbortSignal,
): Promise<T> {
  if (!base.startsWith("/public/"))
    return (await api.get<T>(base + suffix, { signal })).data;
  const scoped = await domainSession();
  const credentials =
    scoped.enabled &&
    scoped.authenticated &&
    base === "/public/w/" + scoped.slug
      ? "same-origin"
      : "omit";
  const response = await fetch("/api" + base + suffix, {
    credentials,
    cache: "no-cache",
    signal,
    headers: { Accept: "application/json" },
  });
  if (!response.ok) throw new Error(String(response.status));
  return response.json() as Promise<T>;
}

export function newSpaceKey() {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) =>
    byte.toString(16).padStart(2, "0"),
  ).join("");
}
