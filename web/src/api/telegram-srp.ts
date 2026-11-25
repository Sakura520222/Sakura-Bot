// Telegram's 2048-bit SRP group, published in the MTProto authentication specification.
// Password-derived values stay in this document. Only A and M1 are sent to the worker.
const telegramPrime = "c71caeb9c6b1c9048e6c522f70f13f73980d40238e3e21c14934d037563d930f"+
  "48198a0aa7c14058229493d22530f4dbfa336f6e0ac925139543aed44cce7c37"+
  "20fd51f69458705ac68cd4fe6b6b13abdc9746512969328454f18faf8c595f64"+
  "2477fe96bb2a941d5bcd1d4ac8cc49880708fa9b378e3c4f3a9060bee67cf9a4"+
  "a4a695811051907e162753b56b0f6b410dba74d8a84b2a14b3144e0ef1284754"+
  "fd17ed950d5965b4b9dd46582db1178d169c6bc465b0d6ff9ca3928fef5b9ae4"+
  "e418fc15e83ebea0f87fa9ff5eed70050ded2849f47bf959d956850ce929851f"+
  "0d8115f635b105ee2e4e15d04b2454bf6f4fadf034b10403119cd8e3b92fcc5b";

export interface SRPParameters { salt1:string; salt2:string; p:string; g:number; b:string }
function decode(s:string) { return Uint8Array.from(atob(s),c=>c.charCodeAt(0)); }
function encode(v:Uint8Array) { return btoa(String.fromCharCode(...v)); }
function hex(b:Uint8Array) {return Array.from(b,v=>v.toString(16).padStart(2,"0")).join("");}
function num(b:Uint8Array) { return BigInt("0x"+hex(b)); }
function padded(v:bigint) {
  const s=v.toString(16).padStart(512,"0");
  if(s.length!==512) throw new Error("Invalid SRP value");
  return Uint8Array.from(s.match(/../g)!,p=>parseInt(p,16));
}
async function hash(...parts:Uint8Array[]) {
  const input=new Uint8Array(parts.reduce((n,p)=>n+p.length,0));
  let offset=0;for(const p of parts){input.set(p,offset);offset+=p.length;}
  try {return new Uint8Array(await crypto.subtle.digest("SHA-256",input));}finally{input.fill(0);}
}
function pow(base:bigint,exp:bigint,p:bigint) {
  let v=1n;
  while(exp>0n){if(exp&1n)v=v*base%p;base=base*base%p;exp>>=1n;}
  return v;
}

// Protocol and byte order: https://core.telegram.org/api/srp
export async function telegramSRP(input:SRPParameters,password:string,random=crypto.getRandomValues(new Uint8Array(256))){
  const prime=decode(input.p), s1=decode(input.salt1),s2=decode(input.salt2),server=decode(input.b);
  if(hex(prime)!==telegramPrime || ![2,3,4,5,6,7].includes(input.g) || !s1.length || !s2.length ||
     s1.length>128 || s2.length>128 || !server.length || server.length>256 || random.length!==256) throw new Error("Unsupported Telegram SRP parameters");
  const p=num(prime),g=BigInt(input.g),b=num(server),a=num(random),A=pow(g,a,p);
  const lower=1n<<1984n;
  if(b<=0n || b>=p || A<lower || A>=p-lower) throw new Error("Invalid Telegram SRP group value");
  const secret=new TextEncoder().encode(password);
  let ph1:Uint8Array|undefined,derived:Uint8Array|undefined;
  try {
    ph1=await hash(s2,await hash(s1,secret,s1),s2);
    const key=await crypto.subtle.importKey("raw",new Uint8Array(ph1),"PBKDF2",false,["deriveBits"]);
    derived=new Uint8Array(await crypto.subtle.deriveBits({name:"PBKDF2",hash:"SHA-512",salt:s1,iterations:100000},key,512));
    const x=num(await hash(s2,derived,s2)),gb=padded(g),Ab=padded(A),Bb=padded(b);
    const k=num(await hash(prime,gb)),u=num(await hash(Ab,Bb));
    const t=(b-(k*pow(g,x,p)%p)+p)%p;
    if(u===0n||t<lower||t>=p-lower)throw new Error("Invalid Telegram SRP challenge");
    const K=await hash(padded(pow(t,a+u*x,p)));
    const xor=await hash(prime),gh=await hash(gb);
    for(let i=0;i<xor.length;i++)xor[i]^=gh[i]!;
    const M1=await hash(xor,await hash(s1),await hash(s2),Ab,Bb,K);
    return {a:encode(Ab),m1:encode(M1)};
  } finally { secret.fill(0); ph1?.fill(0); derived?.fill(0);random.fill(0); }
}
