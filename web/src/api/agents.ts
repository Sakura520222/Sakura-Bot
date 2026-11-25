import api from "./client";
import type {PlatformModelPrice} from "./billing";
export interface AgentPolicy {version:number;enabled:boolean;model:string;credential_id?:string;byok:boolean;max_steps:number;timeout_seconds:number;tags:string[]}
export interface AgentRun {id:string;community_id:string;asset_id:string;actor_id:string;instruction:string;state:string;step:number;max_steps:number;result?:string;reason?:string;deadline:number;created_at:number}
export interface AgentStep {number:number;state:string;tool:string;risk:number;arguments?:string;output?:string;decision?:string;decided_by?:string;usage_id?:string;cost_micros:number;input_tokens:number;output_tokens:number}
export interface AgentDetail {run:AgentRun;steps:AgentStep[];telegram_url?:string}
export interface AgentDraft {id:string;asset_id:string;title:string;body:string}
export interface AgentOverview {policy:AgentPolicy;runs:AgentRun[];drafts:AgentDraft[];events:{event:string;actor_id:string;detail:string;created_at:number}[];can_configure:boolean;can_approve:boolean;can_grant:boolean;platform_price:PlatformModelPrice|null}
const root=(community:string)=>`/v1/communities/${encodeURIComponent(community)}/agent`;
export async function loadAgents(community:string,signal:AbortSignal):Promise<AgentOverview>{return (await api.get(root(community),{signal})).data.data}
export async function saveAgent(community:string,policy:{version:number;enabled:boolean;model:string;credential_id:string;max_steps:number;timeout_seconds:number}){await api.put(root(community)+"/policy",policy)}
export async function grantAgentTags(community:string,version:number,tags:string[]){await api.put(root(community)+"/tag-grant",{version,tags})}
export async function startAgent(community:string,asset:string,instruction:string,version:number,priceVersion:string,key:string):Promise<string>{
  return (await api.post(root(community)+"/runs",{asset_id:asset,instruction,version,price_version:priceVersion},{headers:{"Idempotency-Key":key}})).data.data.id
}
export async function agentDetails(community:string,id:string,signal:AbortSignal):Promise<AgentDetail>{return (await api.get(root(community)+"/runs/"+encodeURIComponent(id),{signal})).data.data}
export async function cancelAgent(community:string,id:string){await api.post(root(community)+"/runs/"+encodeURIComponent(id)+"/cancel",{})}
export async function decideAgent(community:string,id:string,step:number,approve:boolean){await api.post(root(community)+"/runs/"+encodeURIComponent(id)+"/decision",{step,approve})}
