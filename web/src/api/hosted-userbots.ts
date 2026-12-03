import api from "./client";
import type { SRPParameters } from "./telegram-srp";
export interface HostedBot {id:string;telegram_id?:string;state:string;owned:boolean;generation:number;deadline_ms:number;last_error?:string;next_ms?:number}
export interface LoginPrompt {kind:string;nonce?:string;until_ms:number;qr_png?:string;srp?:SRPParameters}
export interface HistoryJob {id:string;account_id:string;managed_chat_id:string;community_id:string;state:string;since:number;max_messages:number;seen_count:number;saved_count:number;last_error?:string}
interface Envelope<T>{data:T}
const root="/v1/telegram/userbots";
const settingsPath = "/v1/admin/telegram/userbots/settings";
export interface HostedUserBotSettings { editable: boolean; enabled: boolean; running: boolean }
export async function getHostedUserBotSettings() {
  return (await api.get<Envelope<HostedUserBotSettings>>(settingsPath)).data.data;
}
export async function saveHostedUserBotSettings(enabled: boolean) {
  return (await api.put<Envelope<HostedUserBotSettings>>(settingsPath, { enabled })).data.data;
}
const path=(id:string)=>root+"/"+encodeURIComponent(id);
export async function hostedBots(signal?: AbortSignal){return (await api.get<Envelope<{enabled:boolean;eligible:boolean;items:HostedBot[]}>>(root,{signal})).data.data;}
export async function startUserBot(){return (await api.post<Envelope<{id:string}>>(root,{consent:true})).data.data.id;}
export async function stopUserBot(id:string){await api.delete(path(id));}
export async function userBotPrompt(id:string){return (await api.get<Envelope<LoginPrompt>>(path(id)+"/prompt")).data.data;}
export async function submitProof(id:string,proof:{nonce:string;a:string;m1:string}){await api.post(path(id)+"/proof",proof);}
export async function historyJobs(id:string){return (await api.get<Envelope<{items:HistoryJob[]}>>(path(id)+"/history")).data.data.items;}
export async function stopHistory(id:string,job:string){await api.delete(path(id)+"/history/"+encodeURIComponent(job));}
export async function startHistory(account:string,community:string,asset:string,days:number,max:number,invite:string){
  await api.post("/v1/communities/"+encodeURIComponent(community)+"/managed-chats/"+encodeURIComponent(asset)+"/userbot-history",{account_id:account,days,max_messages:max,consent:true,invite_link:invite});
}
