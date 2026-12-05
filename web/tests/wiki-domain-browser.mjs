import assert from "node:assert/strict";
import {readFile} from "node:fs/promises";
import {chromium} from "playwright-core";

// Exercise the production build on two isolated HTTPS origins in Chromium.
// Every navigation and resource is fulfilled locally.
const dist=new URL("../dist/",import.meta.url);
const main="console.wiki.test",reader="reader.wiki.test";
const cid="1".repeat(32),sid="2".repeat(32),challenge="3".repeat(64),code="4".repeat(64);
const sourceTenant="5".repeat(32),targetTenant="6".repeat(32);
const authPath="/w-auth?host="+reader+"&challenge="+challenge;
const space={id:sid,community_id:cid,slug:"handbook",name:"Domain fixture",current:"edition",public_current:"",enabled:false,version:1};
const spaceBase="/api/v1/communities/"+cid+"/wiki-spaces";
const browser=await chromium.launch({...(process.env.CHROME_PATH?{executablePath:process.env.CHROME_PATH}:{}),args:["--disable-gpu","--disable-background-networking"]});
try{
 const ctx=await browser.newContext({locale:"en-US",viewport:{width:1000,height:800}});
 await ctx.addInitScript(()=>{
   const original=window.fetch;
   window.fetch=async(input,init)=>{
     const u=new URL(typeof input==="string"?input:input.url,location.origin);
     if(u.pathname.includes("/api/public/w/")||u.pathname==="/_wiki/exchange"){
       await window.domainProbe({path:u.pathname,host:u.hostname,credentials:init?.credentials,hash:location.hash});
     }
     return original(input,init);
   };
 });
 const probes=[];await ctx.exposeBinding("domainProbe",(_,v)=>probes.push(v));
 let consoleLogin=false,readerLogin=false,exchange=0,approvals=0,unsafe=false,unsafeReturn=false;
 let activeTenant=sourceTenant,activeUser="fixture",switchMode="",switches=0,changedUser=false,sourceCSRF="test-csrf";
 const csrf=()=>activeTenant===targetTenant?"target-csrf":sourceCSRF;
 let config={available:true};const actions=[];
 const errors=[];
 ctx.on("page",p=>p.on("pageerror",err=>errors.push(err.message)));
 await ctx.route("**/*",async r=>{
   const req=r.request(),url=new URL(req.url()),host=url.hostname,p=url.pathname,m=req.method();
   assert.ok(host===main||host===reader,"unexpected destination "+host);
   const raw=(data,status=200)=>r.fulfill({status,json:data});
   const ok=data=>raw({code:"OK",data});
   if(m==="POST" && (p.startsWith("/_wiki/")||p==="/api/v1/wiki-domains/authorize"||p==="/api/v1/team/switch"))
    assert.equal(req.headers().origin,"https://"+host,"the server requires a same-origin POST");
   if(p==="/_wiki/session")return raw(host===reader?{enabled:true,authenticated:readerLogin,slug:"handbook"}:{enabled:false});
   if(p==="/_wiki/start"){assert.equal(host,reader);assert.equal(m,"POST");return raw({location:"https://"+main+authPath});}
   if(p==="/_wiki/exchange"){exchange++;assert.equal(host,reader);assert.deepEqual(req.postDataJSON(),{code});readerLogin=!unsafeReturn;return raw({location:unsafeReturn?"//outside.invalid":"/w/handbook"});}
   if(p==="/_wiki/logout"){assert.equal(host,reader);assert.equal(m,"POST");readerLogin=false;return raw({ok:true});}
   if(p==="/api/v1/auth/session")return ok({authenticated:consoleLogin,username:"fixture-owner",roles:["tenant_owner"],user_id:activeUser,tenant_id:activeTenant,community_id:cid,csrf_token:csrf(),legacy_admin_access:false,wiki_spaces_available:true,deploy_mode:"saas",https:true});
   if(p==="/api/v1/team/switch"){
    assert.equal(host,main);assert.equal(m,"POST");assert.equal(switchMode,"eligible");
    assert.equal(req.headers()["x-csrf-token"],sourceCSRF);
    assert.equal(req.headers()["x-tenant-id"],undefined);
    assert.equal(req.headers().referer,undefined);
    assert.deepEqual(req.postDataJSON(),{tenant_id:targetTenant});
    switches++;activeTenant=targetTenant;
    if(changedUser)activeUser="another-user";
    return ok({tenant_id:targetTenant});
   }
   if(p==="/api/v1/wiki-domains/authorize"){
    approvals++;assert.equal(host,main);assert.equal(m,"POST");assert.ok(consoleLogin);
    assert.equal(req.headers()["x-csrf-token"],csrf());assert.deepEqual(req.postDataJSON(),{host:reader,challenge});
    assert.equal(req.headers()["x-tenant-id"],undefined);
    assert.equal(req.headers().referer,undefined);
    if(switchMode==="foreign") return raw({code:"FORBIDDEN"},403);
    if(switchMode==="eligible"&&activeTenant!==targetTenant)
      return raw({code:"WIKI_TENANT_SELECTION_REQUIRED",params:{tenant_id:targetTenant}},409);
    return ok({location:"https://"+(unsafe?reader+".outside.invalid":reader)+"/_wiki/receive#"+code});
   }
   if(p===spaceBase+"/"+sid+"/domain"){
    actions.push(m);
    if(m==="PUT"){assert.deepEqual(req.postDataJSON(),{host:reader});config={available:true,pending:reader,record:"_sakura-wiki."+reader,value:"fixture-dns-token",expires_at:1900000000};}
    if(m==="POST"){assert.deepEqual(req.postDataJSON(),{});config={available:true,bound:{host:reader,verified_at:1800000000}};}
    if(m==="DELETE")config={available:true};
    return ok(config);
   }
   if(p==="/api/v1/communities")return ok({items:[{id:cid,name:"Fixture community"}],community_roles:{}});
   if(p===spaceBase)return ok([space]);
   if(p.endsWith("/managed-chats"))return ok({items:[]});
   if(p===spaceBase+"/"+sid+"/grants"||p===spaceBase+"/"+sid+"/readers")return ok([]);
   if(p==="/api/v1/team")return ok({members:[]});
   if(p.startsWith("/api/public/w/")||p.startsWith(spaceBase+"/"+sid+"/read")){
    if(host===reader&&!readerLogin)return raw({error:"private"},404);
    return raw(p.endsWith("/graph")?{nodes:[],edges:[]}:{name:space.name,slug:space.slug,pages:[]});
   }
   if(p.startsWith("/api/"))return ok({});
   if(p.startsWith("/assets/")&&/^\/assets\/[\w.-]+$/.test(p)){
    const suffix=p.split(".").pop();
    return r.fulfill({body:await readFile(new URL(p.slice(1),dist)),contentType:suffix==="js"?"application/javascript":suffix==="css"?"text/css":"application/octet-stream"});
   }
   if(p==="/favicon.ico")return r.fulfill({status:204,body:""});
   return r.fulfill({body:await readFile(new URL("index.html",dist)),contentType:"text/html"});
 });
 const page=await ctx.newPage();
 await page.goto("https://"+main+"/w/handbook");await page.getByRole("heading",{name:space.name}).waitFor();
 assert.ok(probes.some(x=>x.host===main&&x.credentials==="omit"));
 await page.goto("https://"+reader+"/w/handbook");
 await page.getByRole("button",{name:"Sign in to this Wiki"}).click();
 await page.getByRole("link",{name:"Open console sign-in"}).waitFor();
 assert.equal(new URL(page.url()).hostname,main);
 assert.equal(await page.getByRole("link",{name:"Open console sign-in"}).getAttribute("target"),"_blank");
 assert.equal(approvals,0);
 consoleLogin=true;await page.getByRole("button",{name:"Check sign-in"}).click();
 await page.getByText("Signed in as fixture-owner").waitFor();
 unsafe=true;await page.getByRole("button",{name:"Authorize this domain"}).click();
 await page.getByText("This authorization request is invalid or expired.",{exact:false}).waitFor();assert.equal(exchange,0);
 unsafe=false;await page.getByRole("button",{name:"Authorize this domain"}).click();
 await page.getByRole("heading",{name:space.name}).waitFor();assert.equal(page.url(),"https://"+reader+"/w/handbook");
 assert.equal(exchange,1);assert.equal(approvals,2);
 assert.ok(probes.some(x=>x.path==="/_wiki/exchange"&&x.hash===""&&x.credentials==="same-origin"));
 assert.ok(probes.some(x=>x.host===reader&&x.path.includes("/api/public/w/")&&x.credentials==="omit"));
 assert.ok(probes.some(x=>x.host===reader&&x.path.includes("/api/public/w/")&&x.credentials==="same-origin"));
 await page.getByRole("button",{name:"Sign out of this Wiki"}).click();await page.getByRole("button",{name:"Sign in to this Wiki"}).waitFor();
 unsafeReturn=true;await page.goto("https://"+reader+"/_wiki/receive#"+code);await page.getByRole("alert").waitFor();assert.equal(page.url(),"https://"+reader+"/_wiki/receive");
 await page.goto("https://"+reader+"/_wiki/receive#bad");await page.getByRole("alert").waitFor();assert.equal(exchange,2);

 switchMode="foreign";unsafeReturn=false;
 await page.goto("https://"+main+authPath);
 await page.getByRole("button",{name:"Authorize this domain"}).click();
 await page.getByText("This authorization request is invalid or expired.",{exact:false}).waitFor();
 assert.equal(await page.getByRole("button",{name:"Switch tenant and authorize"}).count(),0);
 assert.equal(switches,0);

 switchMode="eligible";
 const beforeSwitch=approvals;
 await page.goto("https://"+main+authPath);
 await page.getByRole("button",{name:"Authorize this domain"}).click();
 const continueSwitch=page.getByRole("button",{name:"Switch tenant and authorize"});
 await continueSwitch.waitFor();
 assert.equal(page.url(),"https://"+main+authPath);
 assert.equal(switches,0);
 assert.equal(exchange,2);
 sourceCSRF="rotated-source-csrf";
 await page.evaluate(()=>window.dispatchEvent(new Event("focus")));
 await continueSwitch.waitFor({state:"hidden"});
 assert.equal(switches,0);
 await page.getByRole("button",{name:"Authorize this domain"}).click();
 await continueSwitch.waitFor();
 await continueSwitch.click();
 await page.getByRole("heading",{name:space.name}).waitFor();
 assert.equal(page.url(),"https://"+reader+"/w/handbook");
 assert.equal(switches,1);
 assert.equal(approvals,beforeSwitch+3);
 assert.equal(exchange,3);

 activeTenant=sourceTenant;changedUser=true;
 const beforeIdentityChange=approvals;
 await page.goto("https://"+main+authPath);
 await page.getByRole("button",{name:"Authorize this domain"}).click();
 await continueSwitch.click();
 await page.getByText("Could not switch to the Wiki tenant.",{exact:false}).waitFor();
 assert.equal(page.url(),"https://"+main+authPath);
 assert.equal(switches,2);
 assert.equal(approvals,beforeIdentityChange+1);
 assert.equal(exchange,3);

 activeTenant=sourceTenant;activeUser="fixture";switchMode="";
 await page.goto("https://"+main+"/knowledge/spaces");
 await page.getByText("Space settings",{exact:true}).first().click();
 await page.getByPlaceholder("wiki.example.com").fill(reader);await page.getByRole("button",{name:"Request DNS verification"}).click();
 await page.getByText("TXT record name",{exact:true}).waitFor();
 assert.equal(await page.locator("input[readonly]").filter({visible:true}).last().inputValue(),"fixture-dns-token");
 await page.getByRole("button",{name:"Verify DNS"}).click();await page.getByRole("link",{name:reader}).waitFor();
 await page.getByRole("button",{name:"Remove domain"}).click();await page.locator(".n-popconfirm__action").getByRole("button").last().click();
 await page.getByRole("link",{name:reader}).waitFor({state:"detached"});
 assert.deepEqual(actions,["GET","PUT","POST","DELETE"]);assert.deepEqual(errors,[]);
 console.log("PASS Wiki domain management, explicit tenant switch, same-origin reader sessions, safe redirect and one-time code handling");
}finally{await browser.close();}
