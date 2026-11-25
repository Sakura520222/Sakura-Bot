import api from "./client";
import type { Community } from "./onboarding";

export type TeamRole = "tenant_owner" | "tenant_admin" | "community_admin" | "moderator" | "analyst" | "auditor" | "operator" | "community_member";
export interface Assignment { role: TeamRole; community_ids: string[] }
export interface Membership { tenant_id: string; name: string; role: TeamRole }
export interface Invitation extends Assignment { id: string; tenant_id: string; tenant_name: string; target: string; inviter: string; expires_at: string }
export interface Member extends Assignment { user_id: string; username: string; display_name: string }
interface TeamEvent { id: string; action: string; actor_id: string; target_id: string; created_at: string }
export interface TeamOverview { members: Member[]; invitations: Invitation[]; events: TeamEvent[] }
interface Result<T> { data: T }
export type CommunityEdit = Pick<Community,"slug"|"name"|"locale"|"telegram_admin_sync_policy">;

export async function myTeams() {
  const {data} = await api.get<Result<{ memberships: Membership[]; invitations: Invitation[] }>>("/v1/team/me");
  return data.data;
}
export async function teamOverview(){
  const {data}=await api.get<Result<TeamOverview>>("/v1/team");
  return data.data;
}
export async function switchTeam(tenant_id: string){ await api.post("/v1/team/switch",{tenant_id}); }
export async function respondInvite(id: string,accept: boolean){ await api.post(`/v1/team/invites/${encodeURIComponent(id)}/respond`,{accept}); }
export async function inviteMember(username:string,assignment: Assignment){ await api.post("/v1/team/invites",{username,...assignment}); }
export async function cancelInvite(id:string){ await api.delete(`/v1/team/invites/${encodeURIComponent(id)}`); }
export async function changeMember(id:string,assignment: Assignment){ await api.put(`/v1/team/members/${encodeURIComponent(id)}`,assignment); }
export async function removeMember(id:string){ await api.delete(`/v1/team/members/${encodeURIComponent(id)}`); }
export async function transferTeam(user_id:string){ await api.post("/v1/team/transfer",{user_id,confirmed:true}); }
export async function saveCommunity(id:string,edit:CommunityEdit){
  if(id) await api.put(`/v1/communities/${encodeURIComponent(id)}`,edit);
  else await api.post("/v1/communities",edit);
}
