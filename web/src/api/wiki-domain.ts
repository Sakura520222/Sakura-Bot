export interface DomainSession {enabled:boolean; authenticated?:boolean; slug?:string}
export const validSpaceSlug=(s:string)=>s.length<=64&&/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(s);
const validCode=(s:string)=>/^[0-9a-f]{64}$/.test(s);
export function domainHost(host:string){
  return host.length<=253 && host.includes(".") && !/^[\d.]+$/.test(host)
    && host.split(".").every(label=>label.length<=63 && /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/.test(label));
}

let incoming="";
// main.ts calls this before installing the router or beginning any requests.
export function clearReceiveFragment(){
  if(location.pathname!=="/_wiki/receive" || !location.hash)return;
  const raw=location.hash.slice(1);
  history.replaceState(history.state,"",location.pathname);
  incoming=validCode(raw)?raw:"";
}
export function takeReceiveCode(){clearReceiveFragment();const code=incoming;incoming="";return code;}

let pending:Promise<DomainSession>|undefined;
let saved:DomainSession|undefined;
let until=0;
export async function domainSession(force=false):Promise<DomainSession>{
  if(!force && saved && Date.now()<until)return saved;
  if(pending)return pending;
  pending=(async()=>{
    try{
      const response=await fetch("/_wiki/session",{credentials:"same-origin",cache:"no-store",redirect:"error",headers:{Accept:"application/json"}});
      if(!response.ok)throw new Error();
      const data=await response.json();
      saved=data.enabled===true && typeof data.slug==="string" && validSpaceSlug(data.slug)
        ? {enabled:true,authenticated:data.authenticated===true,slug:data.slug} : {enabled:false};
      until=Date.now()+5000;
      return saved;
    }catch{return {enabled:false};}
    finally{pending=undefined;}
  })();
  return pending;
}
export async function domainPost(path:"start"|"exchange"|"logout",body:object={}):Promise<{location?:string}>{
  const response=await fetch("/_wiki/"+path,{method:"POST",credentials:"same-origin",cache:"no-store",redirect:"error",referrerPolicy:"no-referrer",
    headers:{Accept:"application/json","Content-Type":"application/json"},body:JSON.stringify(body)});
  if(!response.ok)throw new Error();
  saved=undefined;until=0;
  if(path==="logout")return {};
  return response.json();
}
export function authorizeLink(raw:unknown,currentHost:string){
  if(typeof raw!=="string")return "";
  try{
    const u=new URL(raw);
    const q=u.searchParams;
    return u.protocol==="https:" && !u.username && !u.password && !u.hash && u.pathname==="/w-auth"
      && q.size===2 && q.get("host")===currentHost && validCode(q.get("challenge")||"") ? u.href:"";
  }catch{return "";}
}
export function receiveLink(raw:unknown,host:string){
  if(typeof raw!=="string"||!domainHost(host))return "";
  const prefix="https://"+host+"/_wiki/receive#";
  return raw.startsWith(prefix)&&validCode(raw.slice(prefix.length))?raw:"";
}
export function readerReturn(raw:unknown){
  if(typeof raw!=="string" || !raw.startsWith("/w/") || !validSpaceSlug(raw.slice(3)))return "";
  return raw;
}
if(typeof location!=="undefined")clearReceiveFragment();
