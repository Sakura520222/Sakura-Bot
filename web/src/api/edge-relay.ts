import api from "./client";
const base="/v1/telegram/edge-devices";
const path=(id:string)=>base+"/"+encodeURIComponent(id);
interface Result<T>{data:T}
export interface EdgeDevice{id:string;name:string;state:string;owned:boolean;generation:number;expires_ms:number;last_seen_ms:number;fingerprint?:string}
export interface EdgePair {device:EdgeDevice;claim_code:string;claim_until:number}
export interface EdgeJob {id:string;community_id:string;managed_chat_id:string;state:string;seen_count:number;saved_count:number;max_messages:number;last_error?:string}
export async function edgeDevices(){return (await api.get<Result<{enabled:boolean;eligible:boolean;items:EdgeDevice[]}>>(base)).data.data;}
export async function pairDevice(name:string,days:number){return (await api.post<Result<EdgePair>>(base,{name,days,consent:true})).data.data;}
export async function confirmDevice(id:string,fingerprint:string){await api.post(path(id)+"/confirm",{fingerprint});}
export async function revokeDevice(id:string){await api.delete(path(id));}
export async function edgeJobs(id:string){return (await api.get<Result<{items:EdgeJob[]}>>(path(id)+"/history")).data.data.items;}
export async function cancelEdgeJob(device:string,id:string){await api.delete(path(device)+"/history/"+encodeURIComponent(id));}
export async function startEdgeJob(id:string,com:string,asset:string,days:number,max:number){
  await api.post("/v1/communities/"+encodeURIComponent(com)+"/managed-chats/"+encodeURIComponent(asset)+"/edge-history",{device_id:id,days,max_messages:max,consent:true});
}
