import apiClient from "./client";
import type { TenantCompletion } from "./billing";
interface Envelope<T> {data:T}
export interface ShareInfo {id:string;name:string;state?:string;tenant_id?:string}
export interface ShareOwnerState extends ShareInfo {
  ready:boolean;indexed:number;indexed_bytes:number;indexed_attempts_today:number;input_bytes_today:number;skipped:number;
  limits:{daily_posts:number;daily_bytes:number;max_items:number;max_bytes:number;daily_questions:number};
}
export interface SharedRef {source_id:string;source_name:string;message_id:number;revision:number;published_at:number;text?:string}
const sharePath=(community:string,asset:string)=>`/v1/communities/${encodeURIComponent(community)}/managed-chats/${encodeURIComponent(asset)}/knowledge/archive/sharing`;
export async function shareState(community:string,asset:string,signal:AbortSignal) {
  return (await apiClient.get<Envelope<ShareOwnerState>>(sharePath(community,asset),{signal})).data.data;
}
export async function shareConsent(community:string,asset:string,enabled:boolean,name:string,expected:string,signal:AbortSignal) {
  return (await apiClient.put<Envelope<ShareOwnerState>>(sharePath(community,asset),{enabled,name,expected},{signal})).data.data;
}
export async function listShares(admin:boolean,after:string,signal:AbortSignal,state?:string) {
  return (await apiClient.get<Envelope<{items:ShareInfo[];next:string}>>(admin?"/v1/admin/shared-knowledge":"/v1/shared-knowledge/sources",{params:{after,state},signal})).data.data;
}
export async function reviewShare(id:string,approve:boolean,signal:AbortSignal) {
  await apiClient.post("/v1/admin/shared-knowledge/"+encodeURIComponent(id),{approve},{signal});
}
export async function askShared(input:{prompt:string;model?:string;price_version?:string;credential_id?:string;sources:string[]},key:string,signal:AbortSignal) {
  return (await apiClient.post<Envelope<{completion:TenantCompletion;sources:SharedRef[]}>>("/v1/shared-knowledge/questions",input,{signal,timeout:0,headers:{"Idempotency-Key":key}})).data.data;
}
export async function citation(ref:SharedRef,signal:AbortSignal) {
  return (await apiClient.get<Envelope<SharedRef>>(`/v1/shared-knowledge/sources/${encodeURIComponent(ref.source_id)}/messages/${ref.message_id}`,{params:{revision:ref.revision},signal})).data.data;
}
