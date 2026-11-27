<template>
  <section class="page">
    <h2 class="page-title">{{ t("agent.title") }}</h2>
    <n-form-item :label="t('flows.community')"><n-select v-model:value="community" :options="communities" :disabled="saving" /></n-form-item>
    <n-alert v-if="error" type="error" role="alert">{{ error }}</n-alert>
    <n-button v-if="error" size="small" secondary @click="refresh(true)">{{ t("ai.completion.reload") }}</n-button>
    <n-skeleton v-if="!data && loading" text :repeat="4" />
    <n-tabs v-if="data" type="line" v-model:value="tab">
      <n-tab-pane name="runs" :tab="t('agent.runs')">
        <n-card size="small" :title="t('agent.start')">
          <n-alert v-if="!data.policy.enabled" type="info">{{ t("agent.disabled") }}</n-alert>
          <n-form v-else label-placement="top" :disabled="saving" @submit.prevent="start">
            <n-form-item :label="t('agent.asset')"><n-select v-model:value="asset" :options="assets" /></n-form-item>
            <n-form-item :label="t('agent.task')"><n-input v-model:value="instruction" type="textarea" :autosize="{minRows:2,maxRows:8}" /></n-form-item>
            <n-space align="center" justify="space-between" wrap>
              <n-text depth="3">{{ data.policy.model }} · {{ t("agent.bounds",{n:data.policy.max_steps,s:data.policy.timeout_seconds}) }}</n-text>
              <n-button type="primary" attr-type="submit" :disabled="!canStart" :loading="saving">{{ t("agent.start") }}</n-button>
            </n-space>
            <n-text v-if="data.policy.byok" depth="3">{{ t("ai.completion.byok") }}</n-text>
            <n-text v-else-if="data.platform_price" depth="3">{{ t("ai.completion.rate",{input:formatMicrosUSD(data.platform_price.input_micros_per_1m),output:formatMicrosUSD(data.platform_price.output_micros_per_1m)}) }}</n-text>
          </n-form>
        </n-card>
        <n-card class="mt-md" size="small" :title="t('agent.history')">
          <template #header-extra><n-button size="small" secondary @click="refresh(false)">{{ t("ai.completion.reload") }}</n-button></template>
          <n-empty v-if="!data.runs.length" :description="t('agent.empty')" />
          <n-select v-else v-model:value="selected" :options="runOptions" />
          <n-space v-if="detail && detail.run.id===selected" vertical class="mt-md">
            <n-text>{{ detail.run.instruction }}</n-text>
            <n-space align="center" wrap>
              <n-tag>{{ stateText(detail.run.state) }}</n-tag>
              <n-text depth="3">{{ detail.run.step }} / {{ detail.run.max_steps }} · {{ t("agent.deadline") }} {{ new Date(detail.run.deadline).toLocaleTimeString() }}</n-text>
              <n-button v-if="isActive(detail.run.state)" size="small" secondary :loading="saving" @click="changeRun('cancel')">{{ t("agent.stop") }}</n-button>
            </n-space>
            <n-alert v-if="detail.run.reason" type="info">{{ t("agent.reason."+detail.run.reason) }}</n-alert>
            <n-list>
              <n-list-item v-for="step in detail.steps" :key="step.number">
                <n-space vertical :size="5">
                  <n-space align="center"><strong>#{{ step.number }} {{ step.tool ? t("agent.tool."+step.tool) : t("agent.plan") }}</strong>
                    <n-tag v-if="step.tool" size="small">L{{ step.risk }}</n-tag><n-text depth="3">{{ stateText(step.state) }}</n-text>
                  </n-space>
                  <pre v-if="step.arguments">{{ step.arguments }}</pre><pre v-if="step.output">{{ step.output }}</pre>
                  <n-text v-if="step.usage_id" depth="3">{{ t("agent.usage",{input:step.input_tokens,output:step.output_tokens,cost:formatMicrosUSD(step.cost_micros)}) }}</n-text>
                  <n-text v-if="step.decided_by" depth="3">{{ stateText(step.decision || "") }} · {{ step.decided_by }}</n-text>
                  <n-space v-if="detail.run.state==='approval' && step.number===detail.run.step && data.can_approve">
                    <n-button size="small" type="warning" :loading="saving" @click="changeRun('approve')">{{ t("agent.approve") }}</n-button>
                    <n-button size="small" secondary :disabled="saving" @click="changeRun('reject')">{{ t("agent.reject") }}</n-button>
                    <n-button v-if="detail.telegram_url" size="small" secondary tag="a" :href="detail.telegram_url" target="_blank" rel="noopener noreferrer">{{ t("agent.telegram") }}</n-button>
                  </n-space>
                </n-space>
              </n-list-item>
            </n-list>
            <p v-if="detail.run.result" class="answer">{{ detail.run.result }}</p>
          </n-space>
        </n-card>
      </n-tab-pane>
      <n-tab-pane name="drafts" :tab="t('agent.drafts')">
        <n-empty v-if="!data.drafts.length" :description="t('agent.no_drafts')" />
        <n-collapse v-else><n-collapse-item v-for="d in data.drafts" :key="d.id" :name="d.id" :title="d.title">
          <n-text depth="3">{{ d.id }}</n-text><p class="answer">{{ d.body }}</p>
        </n-collapse-item></n-collapse>
      </n-tab-pane>
      <n-tab-pane name="policy" :tab="t('agent.policy')">
        <n-card v-if="data.can_configure" size="small" :title="t('agent.policy')">
          <n-form label-placement="top" :disabled="saving" @submit.prevent="savePolicy">
            <n-form-item :label="t('agent.enabled')"><n-switch v-model:value="form.enabled" /></n-form-item>
            <n-form-item :label="t('ai.completion.source')"><n-select v-model:value="form.source" :options="providers" /></n-form-item>
            <n-form-item v-if="form.source!=='platform'" :label="t('ai.completion.model')"><n-input v-model:value="form.model" /></n-form-item>
            <n-space wrap><n-form-item :label="t('agent.max_steps')"><n-input-number v-model:value="form.steps" :min="1" :max="12" :precision="0" /></n-form-item>
              <n-form-item :label="t('agent.timeout')"><n-input-number v-model:value="form.timeout" :min="30" :max="1800" :precision="0" /></n-form-item></n-space>
            <n-text depth="3">{{ t("agent.policy_hint") }}</n-text>
            <n-space justify="end"><n-button type="primary" attr-type="submit" :loading="saving" :disabled="!canSave">{{ t("agent.save") }}</n-button></n-space>
          </n-form>
        </n-card>
        <n-card v-if="data.can_grant && data.policy.enabled" class="mt-md" size="small" :title="t('agent.tag_grant')">
          <n-space vertical><n-text>{{ t("agent.tag_hint") }}</n-text>
            <n-input v-model:value="tags" type="textarea" :autosize="{minRows:2,maxRows:8}" :disabled="saving" />
            <n-space justify="end"><n-button secondary :loading="saving" @click="saveTags">{{ t("agent.grant") }}</n-button></n-space>
          </n-space>
        </n-card>
        <n-card v-if="data.can_approve && data.events.length" class="mt-md" size="small" :title="t('agent.audit')">
          <n-list><n-list-item v-for="(e,i) in data.events" :key="i"><n-text>{{ t("agent.event."+e.event) }} · {{ new Date(e.created_at).toLocaleString() }}</n-text><pre>{{ e.actor_id }} · {{ e.detail }}</pre></n-list-item></n-list>
        </n-card>
        <n-text v-if="!data.can_approve">{{ t("agent.read_policy",{state:stateText(data.policy.enabled?'enabled':'disabled'),tags:data.policy.tags.join(', ')||'—'}) }}</n-text>
      </n-tab-pane>
    </n-tabs>
  </section>
</template>
<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import {computed,onMounted,onUnmounted,reactive,ref,watch} from "vue";
import {useI18n} from "@/i18n";
import {listCommunities,listManagedChats} from "@/api/onboarding";
import {listBYOKCredentials,formatMicrosUSD,type BYOKCredentialItem} from "@/api/billing";
import {loadAgents,saveAgent,grantAgentTags,startAgent,agentDetails,cancelAgent,decideAgent,type AgentOverview,type AgentDetail} from "@/api/agents";
import {saveError} from "@/composables/autosave";
const {t}=useI18n();
const communities=ref<{label:string;value:string}[]>([]),assets=ref<{label:string;value:string}[]>([]),creds=ref<BYOKCredentialItem[]>([]);
const community=ref<string|null>(null),asset=ref<string|null>(null),selected=ref<string|null>(null),instruction=ref(""),error=ref(""),tab=ref("runs"),tags=ref("");
const data=ref<AgentOverview|null>(null),detail=ref<AgentDetail|null>(null),loading=ref(false),saving=ref(false);
const form=reactive({enabled:false,source:null as string|null,model:"",steps:6 as number|null,timeout:300 as number|null});
let controller=new AbortController(), detailRequest:AbortController|undefined, timer:ReturnType<typeof setTimeout>|undefined;
let disposed=false;
const stateText=(state:string)=>t("agent.state."+state);
const isActive=(state:string)=>["queued","planning","ready","approval"].includes(state);
const runOptions=computed(()=>data.value?.runs.map(r=>({label:stateText(r.state)+" · "+r.instruction.slice(0,70),value:r.id}))||[]);
const providers=computed(()=>[...(data.value?.platform_price?[{label:t("ai.completion.platform",{model:data.value.platform_price.model}),value:"platform"}]:[]),...creds.value.filter(c=>c.enabled).map(c=>({label:c.name,value:c.id}))]);
const canStart=computed(()=>asset.value&&instruction.value.trim()&&data.value?.policy.enabled&&(data.value.policy.byok||data.value.policy.model===data.value.platform_price?.model));
const canSave=computed(()=>form.steps&&form.timeout&&(!form.enabled||(form.source&&(form.source==="platform"?!!data.value?.platform_price:!!form.model.trim()))));
function report(e:unknown){error.value=(e as {response?:{data?:{message?:string}}})?.response?.data?.message || saveError(e)}
function schedule(){if(timer)clearTimeout(timer);if(!disposed && data.value?.runs.some(r=>isActive(r.state)))timer=setTimeout(()=>{if(!saving.value && !document.hidden)void refresh(false);else schedule()},2200)}
async function refresh(init:boolean){
  if(disposed || !community.value)return;
  controller.abort();const c=controller=new AbortController();const cid=community.value;loading.value=true;
  try{
    const d=await loadAgents(cid,c.signal);if(c.signal.aborted)return;data.value=d;
    if(init){
      const [chats,keys]=await Promise.all([listManagedChats(cid,c.signal),d.can_configure?listBYOKCredentials().catch(()=>({items:[]})):Promise.resolve({items:[]})]);
      if(c.signal.aborted)return;
      assets.value=chats.map(v=>({label:getChannelName(v.telegram_chat_id, v.username, v.title),value:v.id}));if(!assets.value.some(a=>a.value===asset.value))asset.value=assets.value[0]?.value||null;
      creds.value=keys.items;form.enabled=d.policy.enabled;form.model=d.policy.model;form.source=d.policy.byok?d.policy.credential_id||null:d.platform_price?"platform":creds.value[0]?.id||null;
      form.steps=d.policy.max_steps;form.timeout=d.policy.timeout_seconds;tags.value=d.policy.tags.join("\n");
    }
    if(!selected.value&&d.runs.length)selected.value=d.runs[0].id;else await readDetail();
    error.value="";
  }catch(e){if(!c.signal.aborted)report(e)}finally{if(!c.signal.aborted){loading.value=false;schedule()}}
}
async function readDetail(){detailRequest?.abort();if(!community.value||!selected.value){detail.value=null;return}
  const req=detailRequest=new AbortController();try{const d=await agentDetails(community.value,selected.value,req.signal);if(!req.signal.aborted)detail.value=d}catch(e){if(!req.signal.aborted){detail.value=null;report(e)}}}
watch(community,()=>{selected.value=null;detail.value=null;data.value=null;asset.value=null;instruction.value="";tab.value="runs";void refresh(true)});
watch(selected,()=>void readDetail());
async function action(f:(cid:string)=>Promise<unknown>,init=false){if(!community.value||saving.value)return;saving.value=true;error.value="";
  try{await f(community.value);await refresh(init)}catch(e){report(e)}finally{saving.value=false;schedule()}}
function savePolicy(){const d=data.value;if(!d||!canSave.value)return;void action(cid=>saveAgent(cid,{version:d.policy.version,enabled:form.enabled,
  model:form.source==="platform"?d.platform_price?.model||"":form.model.trim(),credential_id:form.source==="platform"?"":form.source||"",max_steps:form.steps!,timeout_seconds:form.timeout!}),true)}
function saveTags(){if(!data.value)return;const version=data.value.policy.version;void action(cid=>grantAgentTags(cid,version,tags.value.split("\n").map(v=>v.trim()).filter(Boolean)),true)}
let pendingKey="",pendingFingerprint="";
function start(){const d=data.value;if(!d||!canStart.value||!asset.value)return;
  const target=asset.value, task=instruction.value.trim(), price=d.policy.byok?"":d.platform_price?.price_version||"";
  const fingerprint=JSON.stringify([community.value,target,task,d.policy.version,price]);
  if(fingerprint!==pendingFingerprint){pendingFingerprint=fingerprint;pendingKey=Array.from(crypto.getRandomValues(new Uint8Array(16)),b=>b.toString(16).padStart(2,"0")).join("")}
  void action(async cid=>{selected.value=await startAgent(cid,target,task,d.policy.version,price,pendingKey);instruction.value="";pendingFingerprint=""})}
function changeRun(choice:"approve"|"reject"|"cancel"){const r=detail.value?.run;if(!r)return;void action(cid=>choice==="cancel"?cancelAgent(cid,r.id):decideAgent(cid,r.id,r.step,choice==="approve"))}
onMounted(async()=>{try{const list=await listCommunities();communities.value=list.items.map(v=>({label:v.name,value:v.id}));community.value=communities.value[0]?.value||null}catch(e){report(e)}});
onUnmounted(()=>{disposed=true;controller.abort();detailRequest?.abort();clearTimeout(timer)});
</script>
<style scoped>
.page-title{font-size:20px;font-weight:650;color:var(--sb-text);margin-bottom:16px}
.answer,pre{white-space:pre-wrap;overflow-wrap:anywhere}
pre{margin:4px 0;font-family:inherit;color:var(--sb-text-2)}
</style>
