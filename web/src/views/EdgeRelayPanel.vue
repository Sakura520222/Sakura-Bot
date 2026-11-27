<template>
  <n-card v-if="enabled" title="Edge Relay" size="small">
    <n-space vertical>
      <p>{{ t("edge.about") }}</p>
      <n-alert v-if="error" type="error" closable @close="error=''">{{ error }}</n-alert>
      <n-button v-if="eligible" :disabled="busy" @click="beginPair">{{ t("edge.add") }}</n-button>
      <n-text v-else depth="3">{{ t("edge.plan") }}</n-text>
      <div v-for="device in devices" :key="device.id" class="relay-row">
        <div><strong>{{ device.name }}</strong>
          <small>{{ stateLabel(device.state) }} · {{ t("edge.key") }} {{ device.generation }} · {{ t("team.expires") }} {{ date(device.expires_ms) }}</small>
          <small v-if="device.last_seen_ms">{{ t("edge.last_seen") }} {{ date(device.last_seen_ms) }}</small>
        </div>
        <n-space size="small">
          <n-button v-if="device.owned && device.state==='claimed'" size="small" @click="beginConfirm(device.id)">{{ t("edge.confirm") }}</n-button>
          <n-button v-if="device.owned && device.state==='active' && eligible" size="small" @click="openHistory(device.id)">{{ t("hosted.history") }}</n-button>
          <n-popconfirm v-if="['active','pending','claimed'].includes(device.state) && (owner || device.owned)" @positive-click="act(()=>revokeDevice(device.id))">
            <template #trigger><n-button size="small" type="error" secondary :disabled="busy">{{ t("edge.revoke") }}</n-button></template>
            {{ t("edge.revoke_info") }}
          </n-popconfirm>
        </n-space>
      </div>
    </n-space>
    <n-modal :show="modal==='pair'" preset="card" class="relay-dialog" :title="t('edge.add')" @update:show="closeModal">
      <n-space v-if="pair" vertical>
        <p>{{ t("edge.pair_steps") }}</p>
        <code class="relay-command">sakura-worker edge pair --origin {{ origin }} --device {{ pair.device.id }}</code>
        <n-form-item :label="t('edge.code')"><n-input readonly :value="pair.claim_code" /></n-form-item>
        <small>{{ t("team.expires") }} {{ date(pair.claim_until) }}</small>
        <n-button @click="closeModal(false)">{{ t("onboarding.close") }}</n-button>
      </n-space>
      <n-form v-else @submit.prevent="submitPair">
        <n-form-item :label="t('edge.name')"><n-input v-model:value="name" :maxlength="96" /></n-form-item>
        <n-form-item :label="t('edge.days')"><n-input-number v-model:value="expiry" :min="1" :max="365" :precision="0" /></n-form-item>
        <n-checkbox v-model:checked="consent">{{ t("edge.pair_consent") }}</n-checkbox>
        <n-alert v-if="error" type="error">{{ error }}</n-alert>
        <div class="relay-actions"><n-button attr-type="submit" type="primary" :disabled="!name.trim() || !consent || busy || !expiry">{{ t("edge.make_code") }}</n-button></div>
      </n-form>
    </n-modal>
    <n-modal :show="modal==='confirm'" preset="card" class="relay-dialog" :title="t('edge.confirm')" @update:show="closeModal">
      <n-space vertical>
        <n-form-item :label="t('edge.fingerprint')"><n-input v-model:value="fingerprint" :maxlength="64" /></n-form-item>
        <n-alert v-if="error" type="error">{{ error }}</n-alert>
        <n-button type="primary" :disabled="!fingerprintOK || busy" @click="submitConfirm">{{ t("edge.confirm") }}</n-button>
      </n-space>
    </n-modal>
    <n-modal :show="modal==='history'" preset="card" class="relay-dialog" :title="t('hosted.history')" @update:show="closeModal">
      <n-space vertical>
        <n-select v-model:value="community" :options="communities.map(c=>({label:c.name,value:c.id}))" :placeholder="t('onboarding.community')" />
        <n-select v-model:value="asset" :options="channels.map(ch=>({label:getChannelName(ch.telegram_chat_id, ch.username, ch.title),value:ch.id}))" :placeholder="t('hosted.channel')" />
        <n-form-item :label="t('hosted.days')"><n-input-number v-model:value="days" :min="1" :max="365" :precision="0" /></n-form-item>
        <n-form-item :label="t('hosted.max')"><n-input-number v-model:value="maxMessages" :min="1" :max="10000" :precision="0" /></n-form-item>
        <template v-if="channel">
          <small>{{ t("edge.local_setup") }}</small>
          <code class="relay-command">sakura-worker edge login<br>sakura-worker edge allow --channel={{ channel.telegram_chat_id }} --days={{ days || 7 }}<br>sakura-worker edge run</code>
        </template>
        <n-checkbox v-model:checked="historyConsent">{{ t("edge.history_consent") }}</n-checkbox>
        <n-button type="primary" :disabled="!asset || !historyConsent || busy || !days || !maxMessages" @click="submitHistory">{{ t("hosted.start") }}</n-button>
        <n-alert v-if="error" type="error">{{ error }}</n-alert>
        <div v-for="j in jobs" :key="j.id" class="relay-row">
          <div><strong>{{ stateLabel(j.state) }} · {{ j.saved_count }}/{{ j.seen_count }}</strong><small>{{ t("hosted.job_counts") }}<template v-if="j.last_error"> · {{ t('edge.error.'+j.last_error) }}</template></small></div>
          <n-button v-if="j.state==='queued'" size="small" @click="act(()=>cancelEdgeJob(selected,j.id))">{{ t("hosted.cancel") }}</n-button>
        </div>
      </n-space>
    </n-modal>
  </n-card>
</template>
<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import { computed,onMounted,onUnmounted,ref,watch } from "vue";
import { isAxiosError } from "axios";
import { useAuthSession } from "@/api/auth";
import { listCommunities,listManagedChats,type Community,type ManagedChat } from "@/api/onboarding";
import { edgeDevices,pairDevice,confirmDevice,revokeDevice,edgeJobs,cancelEdgeJob,startEdgeJob,type EdgeDevice,type EdgePair,type EdgeJob } from "@/api/edge-relay";
import { useI18n } from "@/i18n";

const {t}=useI18n(),{session}=useAuthSession();
const origin=window.location.origin;
const owner=computed(()=>session.value?.roles?.includes("tenant_owner"));
const enabled=ref(false),eligible=ref(false),busy=ref(false),error=ref(""),devices=ref<EdgeDevice[]>([]),jobs=ref<EdgeJob[]>([]);
const modal=ref(""),selected=ref(""),pair=ref<EdgePair>(),name=ref(""),expiry=ref<number|null>(30),consent=ref(false),fingerprint=ref("");
const fingerprintOK=computed(()=>/^[a-f0-9]{64}$/i.test(fingerprint.value.trim()));
const communities=ref<Community[]>([]),channels=ref<ManagedChat[]>([]),community=ref(""),asset=ref("");
const channel=computed(()=>channels.value.find(c=>c.id===asset.value));
const days=ref<number|null>(7),maxMessages=ref<number|null>(200),historyConsent=ref(false);
let disposed=false,version=0,timer:ReturnType<typeof setTimeout>;
const stateLabel=(state:string)=>t("edge.state."+state);
const date=(ms:number)=>new Date(ms).toLocaleString();
function report(e:unknown){error.value=isAxiosError(e)?e.response?.data?.message??t("edge.failed"):t("edge.failed");}
async function load(){
  const v=++version;clearTimeout(timer);
  try{const data=await edgeDevices();if(disposed||v!==version)return;
    enabled.value=data.enabled;eligible.value=data.eligible;devices.value=data.items;
    if(modal.value==="history"){const id=selected.value,result=await edgeJobs(id);if(!disposed&&v===version&&selected.value===id)jobs.value=result;}
  }catch(e){if(!disposed&&v===version)report(e);}
  finally{if(!disposed&&v===version&&(modal.value==="history"||dataPending()))timer=setTimeout(load,3000);}
}
function dataPending(){return devices.value.some(d=>d.state==="pending"||d.state==="claimed");}
async function act(fn:()=>Promise<void>){if(busy.value)return;busy.value=true;error.value="";try{await fn();await load();}catch(e){report(e);}finally{busy.value=false;}}
function closeModal(show:boolean){if(!show){modal.value="";selected.value="";pair.value=undefined;fingerprint.value="";historyConsent.value=false;}}
function beginPair(){error.value="";name.value="";consent.value=false;pair.value=undefined;modal.value="pair";}
function submitPair(){if(consent.value&&name.value.trim()&&expiry.value)void act(async()=>{pair.value=await pairDevice(name.value.trim(),expiry.value!);});}
function beginConfirm(id:string){selected.value=id;fingerprint.value="";error.value="";modal.value="confirm";}
function submitConfirm(){if(fingerprintOK.value)void act(async()=>{await confirmDevice(selected.value,fingerprint.value.trim().toLowerCase());closeModal(false);});}
async function openHistory(id:string){selected.value=id;error.value="";modal.value="history";jobs.value=[];channels.value=[];community.value="";asset.value="";historyConsent.value=false;
  await act(async()=>{const res=await listCommunities();communities.value=res.items;community.value=res.items[0]?.id??"";});}
watch(community,async(id,_,cancel)=>{channels.value=[];asset.value="";if(!id)return;const controller=new AbortController();cancel(()=>controller.abort());
  try{const list=await listManagedChats(id,controller.signal);if(!controller.signal.aborted){channels.value=list.filter(c=>c.chat_type==="channel");asset.value=channels.value[0]?.id??"";}}
  catch(e){if(!controller.signal.aborted)report(e);}});
watch([asset,days,maxMessages],()=>{historyConsent.value=false;});
function submitHistory(){if(historyConsent.value&&days.value&&maxMessages.value)void act(async()=>{
  await startEdgeJob(selected.value,community.value,asset.value,days.value!,maxMessages.value!);historyConsent.value=false;});}
onMounted(load);onUnmounted(()=>{disposed=true;version++;clearTimeout(timer);pair.value=undefined;});
</script>
<style scoped>
.relay-row{display:flex;justify-content:space-between;align-items:center;flex-wrap:wrap;gap:8px 16px;padding:6px 0}
.relay-row strong,.relay-row small{display:block;overflow-wrap:anywhere}
.relay-row small{color:var(--sb-text-3)}
.relay-command{display:block;white-space:normal;user-select:all;overflow-wrap:anywhere;padding:8px;background:var(--sb-surface-2);border-radius:var(--sb-radius)}
.relay-actions{margin-top:16px;display:flex;justify-content:flex-end}
:global(.relay-dialog){width:min(510px,calc(100vw - 24px))}
</style>
