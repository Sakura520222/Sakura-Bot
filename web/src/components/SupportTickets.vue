<template>
  <n-space vertical>
    <n-space justify="space-between" align="center">
      <strong>{{ t("support.tickets") }}</strong>
      <n-button size="small" secondary :loading="loading" @click="load">{{ t("mguard.reload") }}</n-button>
    </n-space>
    <n-alert v-if="error" type="error" role="status">{{ t(error) }}</n-alert>
    <n-empty v-if="!loading && !tickets.length" :description="t('support.empty')" />
    <n-list v-else>
      <n-list-item v-for="ticket in tickets" :key="ticket.id">
        <n-space vertical size="small">
          <n-space align="center"><strong>{{ t("support."+ticket.resource_kind) }}</strong><n-tag size="small">{{ t("support."+ticket.state) }}</n-tag></n-space>
          <span class="support-text">{{ ticket.reason }}</span>
          <n-text depth="3" class="support-text">{{ t("support.operator") }} {{ ticket.operator_name }} · {{ t("support.until") }} {{ date(ticket.expires_at) }}</n-text>
          <code class="scope">{{ scopeCode(ticket) }}</code>
          <n-space>
            <template v-if="view==='owner'">
              <n-popconfirm v-if="ticket.state==='pending'" @positive-click="decide(ticket,'approve')">
                <template #trigger><n-button size="small" type="primary" :disabled="busy">{{ t("support.approve") }}</n-button></template>
                {{ t("support.confirm", { operator:ticket.operator_name,until:date(ticket.expires_at) }) }}
              </n-popconfirm>
              <n-button v-if="ticket.state==='pending'" size="small" secondary :disabled="busy" @click="decide(ticket,'deny')">{{ t("support.deny") }}</n-button>
              <n-button v-if="ticket.state==='approved'" size="small" type="error" secondary :disabled="busy" @click="decide(ticket,'revoke')">{{ t("support.revoke") }}</n-button>
            </template>
            <n-button v-else-if="ticket.state==='approved'" size="small" type="primary" :disabled="busy" @click="inspect(ticket)">{{ t("support.read") }}</n-button>
            <n-button size="small" secondary :disabled="busy" @click="audit(ticket)">{{ t("support.audit") }}</n-button>
          </n-space>
        </n-space>
      </n-list-item>
    </n-list>
    <n-modal :show="!!result" preset="card" class="modal-responsive" :title="t('support.result')" @update:show="clearResult">
      <template v-if="result?.message">
        <n-text depth="3">#{{ result.message.message_id }} · {{ t("support.revision") }} {{ result.message.revision }}</n-text>
        <p class="support-text">{{ result.message.text }}</p>
      </template>
      <n-descriptions v-else-if="result?.diagnostic" label-placement="top" :column="2">
        <n-descriptions-item :label="t('support.chat_type')">{{ result.diagnostic.chat_type }}</n-descriptions-item>
        <n-descriptions-item :label="t('support.binding')">{{ t(result.diagnostic.enabled?'dist.active':'dist.paused') }}</n-descriptions-item>
        <n-descriptions-item :label="t('onboarding.archive.action')">{{ t(result.diagnostic.archive_enabled?'dist.active':'dist.paused') }} · {{ result.diagnostic.archive_revision }}</n-descriptions-item>
        <n-descriptions-item label="Sakura Guard">{{ result.diagnostic.guard_mode || '—' }}</n-descriptions-item>
      </n-descriptions>
    </n-modal>
    <n-modal :show="!!history" preset="card" class="modal-responsive" :title="t('support.audit')" @update:show="closeHistory">
      <template v-if="history">
        <n-text depth="3">{{ t("support.verified", { n:history.total }) }}</n-text>
        <n-list class="support-history">
          <n-list-item v-for="e in [...history.items].reverse()" :key="e.seq">
            <strong>#{{ e.seq }} · {{ t("support.event."+e.event) }}</strong>
            <div>{{ date(e.at) }} · {{ e.actor==="operator" || e.actor==="owner" ? t("support."+e.actor) : e.actor }} · {{ t("support.code."+e.result) }}</div>
          </n-list-item>
        </n-list>
      </template>
    </n-modal>
  </n-space>
</template>

<script setup lang="ts">
import {onMounted,onUnmounted,ref,watch} from "vue";
import {useI18n} from "@/i18n";
import {decideSupport,listSupport,readSupport,scopeCode,supportAudit,supportError,
  type SupportHistory,type SupportResult,type SupportTicket,type SupportView} from "@/api/break-glass";

const props=defineProps<{view:SupportView;revision?:number}>();
const {t}=useI18n();
const tickets=ref<SupportTicket[]>([]);
const result=ref<SupportResult>();
const history=ref<SupportHistory>();
const loading=ref(false),busy=ref(false),error=ref("");
const date=(ms:number)=>new Date(ms).toLocaleString();
let timer:ReturnType<typeof setTimeout>|undefined;
let active=true;
let viewVersion=0;
function clearResult(show=false){ if(!show){result.value=undefined;clearTimeout(timer);} }
function closeHistory(show:boolean){if(!show)history.value=undefined;}
async function load(){
  loading.value=true;error.value="";clearResult();
  try{const rows=await listSupport(props.view);if(active)tickets.value=rows;}
  catch(e){if(active){tickets.value=[];error.value=supportError(e);}}
  finally{loading.value=false;}
}
async function decide(ticket:SupportTicket,action:string){
  busy.value=true;error.value="";
  try{await decideSupport(ticket,action);await load();}
  catch(e){await load();error.value=supportError(e);}
  finally{busy.value=false;}
}
async function inspect(ticket:SupportTicket){
  clearResult();busy.value=true;error.value="";
  const version=viewVersion;
  try{
    const detail=await readSupport(ticket.id);
    if(!active||version!==viewVersion||document.hidden||Date.now()>=ticket.expires_at)return;
    result.value=detail;
    timer=setTimeout(()=>{clearResult();void load();},ticket.expires_at-Date.now());
  }catch(e){await load();error.value=supportError(e);}
  finally{busy.value=false;}
}
async function audit(ticket:SupportTicket){
  busy.value=true;error.value="";
  try{const v=await supportAudit(props.view,ticket.id);if(active)history.value=v;}
  catch(e){error.value=supportError(e);}
  finally{busy.value=false;}
}
watch(()=>props.revision,load);
onMounted(()=>{
  void load();
  window.addEventListener("blur",clearOnBlur);
  document.addEventListener("visibilitychange",onVisibility);
});
function clearOnBlur(){viewVersion++;clearResult();}
function onVisibility(){if(document.hidden)clearOnBlur();}
onUnmounted(()=>{
  active=false;
  clearResult();
  window.removeEventListener("blur",clearOnBlur);
  document.removeEventListener("visibilitychange",onVisibility);
});
</script>
<style scoped>
.scope,.support-text{white-space:pre-wrap;overflow-wrap:anywhere}
.scope{font-size:.83rem;color:var(--sb-text-2)}
.support-history{max-height:55vh;overflow:auto}
</style>
