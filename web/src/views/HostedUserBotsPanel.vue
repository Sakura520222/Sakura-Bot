<template>
  <n-card v-if="enabled || deployment?.editable || deploymentError" :title="t('hosted.title')" size="small">
    <n-space vertical>
      <n-form-item v-if="deployment?.editable" :label="t('hosted.deployment')">
        <n-space align="center">
          <n-switch v-model:value="deploymentDraft" :disabled="deploymentBusy" :aria-label="t('hosted.deployment')" />
          <n-button size="small" type="primary" :loading="deploymentBusy" :disabled="deploymentDraft === deployment.running && deploymentDraft === deployment.enabled" @click="applyDeployment">
            {{ t('hosted.apply') }}
          </n-button>
        </n-space>
        <template #feedback>{{ t('hosted.deployment_help') }}</template>
      </n-form-item>
      <n-alert v-if="deploymentError" type="error">{{ deploymentError }}</n-alert>
      <n-alert v-else-if="deploymentBusy || (deployment && deployment.enabled !== deployment.running)" type="info">{{ t('hosted.applying') }}</n-alert>
      <n-alert v-if="error" type="error" closable @close="error=''">{{ error }}</n-alert>
      <n-text v-if="enabled && !eligible" depth="3">{{ t("hosted.plan") }}</n-text>
      <n-button v-if="enabled && eligible && !myActive" :disabled="busy || deploymentBusy" @click="consent=false; showConsent=true">{{ t("hosted.enroll") }}</n-button>
      <div v-for="bot in bots" :key="bot.id" class="account-row">
        <div><strong>UserBot · {{ bot.telegram_id || bot.id.slice(-8) }}</strong><small>{{ stateLabel(bot.state) }}<template v-if="bot.last_error"> · {{ failureLabel(bot.last_error) }}</template></small></div>
        <n-space size="small">
          <n-button v-if="bot.owned && bot.state==='authorizing'" size="small" @click="openPrompt(bot.id)">{{ t("hosted.authorize") }}</n-button>
          <n-button v-if="bot.owned && bot.state==='ready'" size="small" @click="openHistory(bot.id)">{{ t("hosted.history") }}</n-button>
          <n-popconfirm v-if="['ready','authorizing'].includes(bot.state) && (bot.owned || owner)" @positive-click="act(()=>stopUserBot(bot.id))">
            <template #trigger><n-button size="small" type="error" secondary :disabled="busy">{{ t("hosted.stop") }}</n-button></template>{{ t("hosted.stop_hint") }}
          </n-popconfirm>
        </n-space>
      </div>
    </n-space>

    <n-modal v-model:show="showConsent" preset="card" class="worker-dialog" :title="t('hosted.enroll')">
      <n-space vertical>
        <p>{{ t("hosted.consent_info") }}</p>
        <n-checkbox v-model:checked="consent">{{ t("hosted.consent") }}</n-checkbox>
        <n-button type="primary" :disabled="!consent || busy" @click="enroll">{{ t("hosted.authorize") }}</n-button>
      </n-space>
    </n-modal>
    <n-modal :show="!!authorizing" preset="card" class="worker-dialog" :title="t('hosted.authorize')" @update:show="togglePrompt">
      <n-space vertical>
        <p>{{ t("hosted.scan") }}</p>
        <img v-if="prompt?.kind==='qr' && prompt.qr_png && prompt.until_ms>Date.now()" class="qr-code" :src="'data:image/png;base64,'+prompt.qr_png" :alt="t('hosted.authorize')">
        <template v-else-if="prompt?.kind==='srp'">
          <n-form-item :label="t('hosted.password')"><n-input v-model:value="password" type="password" :input-props="{autocomplete:'off'}" @keyup.enter="prove" /></n-form-item>
          <p>{{ t("hosted.proof_hint") }}</p>
          <n-button type="primary" :disabled="!password || busy" @click="prove">{{ t("hosted.confirm") }}</n-button>
        </template>
        <n-text v-else depth="3">{{ t("hosted.wait") }}</n-text>
        <n-alert v-if="error" type="error">{{ error }}</n-alert>
      </n-space>
    </n-modal>

    <n-modal :show="!!history" preset="card" class="worker-dialog" :title="t('hosted.history')" @update:show="toggleHistory">
      <n-space vertical>
        <n-select v-model:value="community" :options="communities.map(c=>({label:c.name,value:c.id}))" :placeholder="t('onboarding.community')" />
        <n-select v-model:value="asset" :options="channels.map(c=>({label:getChannelName(c.telegram_chat_id, c.username, c.title),value:c.id}))" :placeholder="t('hosted.channel')" />
        <n-form-item :label="t('hosted.private_link')"><n-input v-model:value="invite" type="password" :input-props="{autocomplete:'off'}" placeholder="https://t.me/+…" /></n-form-item>
        <n-form-item :label="t('hosted.days')"><n-input-number v-model:value="days" :min="1" :max="365" /></n-form-item>
        <n-form-item :label="t('hosted.max')"><n-input-number v-model:value="max" :min="1" :max="10000" /></n-form-item>
        <n-checkbox v-model:checked="historyConsent">{{ t("hosted.history_consent") }}</n-checkbox>
        <n-button type="primary" :disabled="!asset || !historyConsent || busy || !days || !max" @click="submitHistory">{{ t("hosted.start") }}</n-button>
        <n-alert v-if="error" type="error">{{ error }}</n-alert>
        <div v-for="job in jobs" :key="job.id" class="account-row">
          <div><strong>{{ stateLabel(job.state) }} · {{ job.saved_count }}/{{ job.seen_count }}</strong>
            <small>{{ t("hosted.job_counts") }}<template v-if="job.last_error"> · {{ failureLabel(job.last_error) }}</template></small></div>
          <n-button v-if="job.state==='queued'" size="small" @click="act(()=>stopHistory(history,job.id))">{{ t("hosted.cancel") }}</n-button>
        </div>
      </n-space>
    </n-modal>
  </n-card>
</template>
<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import { computed,onMounted,onUnmounted,ref,watch } from "vue";
import { isAxiosError } from "axios";
import { useI18n } from "@/i18n";
import { useAuthSession } from "@/api/auth";
import { listCommunities,listManagedChats,type Community,type ManagedChat } from "@/api/onboarding";
import { hostedBots,startUserBot,stopUserBot,userBotPrompt,submitProof,historyJobs,stopHistory,startHistory,type HostedBot,type LoginPrompt,type HistoryJob } from "@/api/hosted-userbots";
import { getHostedUserBotSettings, saveHostedUserBotSettings, type HostedUserBotSettings } from "@/api/hosted-userbots";
import { telegramSRP } from "@/api/telegram-srp";

const { t }=useI18n(),{session}=useAuthSession();
const props = defineProps<{ manageAccounts: boolean }>();
const bots=ref<HostedBot[]>([]),enabled=ref(false),eligible=ref(false),busy=ref(false),error=ref("");
const deployment = ref<HostedUserBotSettings>();
const deploymentDraft = ref(false);
const deploymentBusy = ref(false);
const deploymentError = ref("");
const consent=ref(false),showConsent=ref(false),authorizing=ref(""),prompt=ref<LoginPrompt>(),password=ref("");
const invite=ref("");
const history=ref(""),jobs=ref<HistoryJob[]>([]),communities=ref<Community[]>([]),channels=ref<ManagedChat[]>([]);
const community=ref(""),asset=ref(""),days=ref<number|null>(7),max=ref<number|null>(200),historyConsent=ref(false);
const owner=computed(()=>session.value?.roles?.includes("tenant_owner"));
const myActive=computed(()=>bots.value.some(b=>b.owned&&["authorizing","ready","revoking"].includes(b.state)));
const stateLabel=(value:string)=>t("hosted.state."+value);
const failureLabel=(value:string)=>t("hosted.error."+value);
let disposed=false,version=0,timer:ReturnType<typeof setTimeout>;
function report(e:unknown){error.value=isAxiosError(e)?e.response?.data?.message??t("hosted.failed"):t("hosted.failed");}
function togglePrompt(show:boolean){if(!show)closePrompt();}
function toggleHistory(show:boolean){if(!show){history.value="";invite.value="";}}
function closePrompt(){authorizing.value="";prompt.value=undefined;password.value="";}
function reportDeployment(e: unknown) {
  deploymentError.value = isAxiosError(e) ? e.response?.data?.message ?? t("hosted.failed") : t("hosted.failed");
}
async function loadDeployment() {
  try {
    const state = await getHostedUserBotSettings();
    if (disposed) return;
    deployment.value = state;
    deploymentDraft.value = state.enabled;
  } catch (e) { if (!disposed) reportDeployment(e); }
}
async function applyDeployment() {
  if (deploymentBusy.value || !deployment.value?.editable) return;
  const next = deploymentDraft.value;
  deploymentBusy.value = true;
  deploymentError.value = "";
  try {
    deployment.value = await saveHostedUserBotSettings(next);
    const deadline = Date.now() + 45_000;
    while (!disposed && deployment.value.running !== next && Date.now() < deadline) {
      await new Promise(resolve => setTimeout(resolve, 1000));
      if (disposed) return;
      try { deployment.value = await getHostedUserBotSettings(); } catch { /* The main Bot is restarting. */ }
    }
    if (!disposed && deployment.value.running === next) await load();
  } catch (e) { if (!disposed) reportDeployment(e); }
  finally { deploymentBusy.value = false; }
}
async function load(){
  if (!props.manageAccounts) return;
  const v=++version;clearTimeout(timer);
  try{
    const data=await hostedBots();if(disposed||v!==version)return;
    bots.value=data.items;enabled.value=data.enabled;eligible.value=data.eligible;
    const target=authorizing.value;
    if(target){
      if(!data.items.some(b=>b.id===target&&b.state==="authorizing"))closePrompt();
      else {const p=await userBotPrompt(target);if(!disposed&&target===authorizing.value&&v===version)prompt.value=p;}
    }
    const id=history.value;if(id){const rows=await historyJobs(id);if(!disposed&&history.value===id&&v===version)jobs.value=rows;}
  }catch(e){if(!disposed&&v===version)report(e);}
  finally{if(!disposed&&v===version&&(authorizing.value||history.value||bots.value.some(b=>b.state==="authorizing"||b.state==="revoking")))timer=setTimeout(load,2000);}
}
async function act(fn:()=>Promise<void>){if(busy.value)return;busy.value=true;error.value="";try{await fn();await load();}catch(e){report(e);}finally{busy.value=false;}}
function enroll(){void act(async()=>{authorizing.value=await startUserBot();showConsent.value=false;});}
function openPrompt(id:string){closePrompt();authorizing.value=id;error.value="";void load();}
async function prove(){
  const p=prompt.value,id=authorizing.value;if(!p?.srp||!p.nonce||!password.value||busy.value)return;
  let secret=password.value;password.value="";
  await act(async()=>{try{const answer=await telegramSRP(p.srp!,secret);secret="";await submitProof(id,{nonce:p.nonce!,...answer});}finally{secret="";}});
}
async function openHistory(id:string){
  history.value=id;jobs.value=[];community.value="";asset.value="";days.value=7;max.value=200;historyConsent.value=false;error.value="";
  await act(async()=>{const res=await listCommunities();communities.value=res.items;community.value=res.items[0]?.id??"";});
}
watch(community,async(id,_,cleanup)=>{channels.value=[];asset.value="";historyConsent.value=false;if(!id)return;
  const controller=new AbortController();cleanup(()=>controller.abort());
  try{const rows=await listManagedChats(id,controller.signal);if(!controller.signal.aborted){channels.value=rows.filter(c=>c.chat_type==="channel");asset.value=channels.value[0]?.id??"";}}
  catch(e){if(!controller.signal.aborted)report(e);}
});
watch(asset,()=>{historyConsent.value=false;invite.value="";});
function submitHistory(){if(!historyConsent.value||!days.value||!max.value)return;void act(async()=>{
  await startHistory(history.value,community.value,asset.value,days.value!,max.value!,invite.value);invite.value="";historyConsent.value=false;
});}
onMounted(() => {
  if (session.value?.is_platform_owner) void loadDeployment();
});
watch(() => props.manageAccounts, (allowed) => {
  if (allowed) void load();
  else {
    version++;
    clearTimeout(timer);
    bots.value = [];
    enabled.value = false;
    eligible.value = false;
    error.value = "";
    closePrompt();
  }
}, { immediate: true });
onUnmounted(()=>{disposed=true;version++;clearTimeout(timer);closePrompt();});
</script>
<style scoped>
.account-row{display:flex;align-items:center;justify-content:space-between;gap:10px;flex-wrap:wrap;padding:5px 0}
.account-row strong,.account-row small{display:block;overflow-wrap:anywhere}
.account-row small{color:var(--sb-text-3)}
.qr-code{width:min(250px,100%);image-rendering:pixelated}
:global(.worker-dialog){width:min(500px,calc(100vw - 24px))}
</style>
