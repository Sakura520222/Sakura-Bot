import api from "./client";
import { useAuthSession } from "./auth";
import { isAxiosError } from "axios";

export type SupportView = "operator" | "owner";
export interface SupportTicket {
  id: string;
  tenant_id: string;
  community_id: string;
  asset_id: string;
  resource_kind: "archive_message" | "chat_diagnostics";
  message_id?: number;
  scope_fingerprint: string;
  operator_name: string;
  reason: string;
  state: string;
  created_at: number;
  expires_at: number;
  approved_revision?: number;
}
export interface SupportHistory {
  total: number;
  head: string;
  items: { seq:number; at:number; event:string; result:string; actor:string; revision?:number }[];
}
export interface SupportResult {
  message?: { message_id:number; published_at:number; revision:number; text:string };
  diagnostic?: { chat_type:string; enabled:boolean; archive_enabled:boolean; archive_revision:number; guard_mode?:string; guard_revision?:number };
}
export interface SupportSeat { username:string; active:boolean; updated_at:number }
const admin = "/v1/admin/break-glass";
const team = "/v1/team/break-glass";
function authorization() {
  return { headers: { "X-CSRF-Token":useAuthSession().session.value?.csrf_token ?? "" } };
}
const base = (view: SupportView) => (view === "owner" ? team : admin) + "/tickets";
export const scopeCode = (t:Pick<SupportTicket,"tenant_id"|"community_id"|"asset_id"|"message_id">) =>
  [t.tenant_id,t.community_id,t.asset_id,...(t.message_id ? [t.message_id] : [])].join("/");
export function parseScope(raw:string) {
  const parts = raw.trim().split("/");
  if (parts.length < 3 || parts.length > 4 || !parts.slice(0,3).every(p=>/^[a-f0-9]{32}$/.test(p))) return null;
  const message = parts[3] ? Number(parts[3]) : 0;
  if (parts.length === 4 && (!/^[1-9][0-9]*$/.test(parts[3]) || !Number.isSafeInteger(message))) return null;
  return { tenant_id:parts[0], community_id:parts[1], asset_id:parts[2],
    resource_kind:message ? "archive_message" : "chat_diagnostics", message_id:message };
}
export async function createSupport(raw:string,reason:string,minutes:number) {
  const scope = parseScope(raw);
  if (!scope) throw new Error("invalid scope");
  await api.post(base("operator"),{...scope,reason,minutes},authorization());
}
export async function listSupport(view:SupportView) {
  return (await api.get<{data:{items:SupportTicket[]}}>(base(view))).data.data.items;
}
export async function decideSupport(t:SupportTicket,decision:string) {
  await api.post(base("owner")+"/"+t.id+"/decision",{decision,scope_fingerprint:t.scope_fingerprint},authorization());
}
export async function readSupport(id:string) {
  return (await api.post<{data:SupportResult}>(base("operator")+"/"+id+"/read",{},authorization())).data.data;
}
export async function supportAudit(view:SupportView,id:string) {
  return (await api.get<{data:SupportHistory}>(base(view)+"/"+id+"/audit")).data.data;
}
export async function listSeats() {
  return (await api.get<{data:{items:SupportSeat[]}}>(admin+"/operators")).data.data.items;
}
export async function saveSeat(username:string,enabled:boolean) {
  await api.post(admin+"/operators",{username,enabled},authorization());
}
export function supportError(e:unknown) {
  const code = isAxiosError(e) ? e.response?.data?.code : "";
  return ({ SUPPORT_EXPIRED:"support.expired", SUPPORT_NOT_AVAILABLE:"support.inaccessible", SUPPORT_FORBIDDEN:"support.inaccessible",
    SUPPORT_STATE_CHANGED:"support.changed", INVALID_SUPPORT_REQUEST:"support.invalid" } as Record<string,string>)[code] ?? "support.unavailable";
}
