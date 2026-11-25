import client from "./client";

export interface CommunityAsset {
  id: string;
  name: string;
  size_bytes: number;
  content_type: string;
  sha256: string;
  created_ms: number;
}
interface Page { items: CommunityAsset[]; next: string }
function base(community: string) { return "/v1/communities/" + encodeURIComponent(community) + "/media"; }
export async function listMedia(community: string,after: string,signal: AbortSignal) {
  const {data} = await client.get<{ data: Page }>(base(community), { params: after ? { after } : {}, signal });
  return data.data;
}
export function newMediaID() {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  return Array.from(bytes, n => n.toString(16).padStart(2, "0")).join("");
}
export async function uploadMedia(community: string,id: string,file: File,signal: AbortSignal) {
  await client.put(base(community) + "/" + encodeURIComponent(id), file, {
    params: { name: file.name }, headers: { "Content-Type": "application/octet-stream" }, signal, timeout: 90000,
  });
}
export async function removeMedia(community: string,id: string) {
  await client.delete(base(community) + "/" + encodeURIComponent(id));
}
export function mediaURL(community:string,id:string) { return "/api" + base(community) + "/" + encodeURIComponent(id); }
