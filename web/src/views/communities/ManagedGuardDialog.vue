<template>
  <n-modal :show="true" preset="card" class="modal-responsive" :title="'Sakura Guard · ' + name"
    :closable="!busy" :close-on-esc="!busy" :mask-closable="!busy" @update:show="close">
    <n-tabs v-model:value="tab" type="line" @update:value="changeTab">
      <n-tab-pane name="policy" :tab="t('mguard.policy')">
        <n-skeleton v-if="loading && !policy" text :repeat="3" />
        <n-form v-if="policy" label-placement="top" :disabled="busy || !canConfigure">
          <n-form-item :label="t('mguard.mode')"><n-select v-model:value="policy.mode" :options="choices(['off','observe','delete'])" /></n-form-item>
          <n-alert v-if="policy.mode === 'delete'" type="warning">{{ t("mguard.delete_hint") }}</n-alert>
          <n-text v-if="policy.mode!=='off' && !policy.rules.length" depth="3">{{ t("guardlist.list_only") }}</n-text>
          <div v-for="(rule,index) in policy.rules" :key="rule.id" class="guard-rule">
            <n-space>
              <n-select v-model:value="rule.target" :options="choices(['message','link'])" :aria-label="t('mguard.target')" />
              <n-select v-model:value="rule.kind" :options="choices(['keyword','regex'])" :aria-label="t('mguard.kind')" />
            </n-space>
            <n-input v-model:value="rule.value" :maxlength="128" :placeholder="t('mguard.pattern')" :aria-label="t('mguard.pattern')" />
            <n-button v-if="canConfigure" size="small" quaternary type="error" @click="policy.rules.splice(index,1)">{{ t("mguard.remove") }}</n-button>
          </div>
          <n-space v-if="canConfigure" class="mt-md">
            <n-button size="small" secondary :disabled="policy.rules.length>=24" @click="addRule">{{ t("mguard.add") }}</n-button>
            <n-button size="small" type="primary" :loading="busy" :disabled="!valid || !dirty" @click="save">{{ t("mguard.save") }}</n-button>
          </n-space>
        </n-form>
      </n-tab-pane>
      <n-tab-pane name="cases" :tab="t('mguard.cases')">
        <n-empty v-if="!cases.length && !loading" :description="t('mguard.empty')" />
        <n-list v-else>
          <n-list-item v-for="c in cases" :key="c.id">
            <div class="case-heading"><strong>#{{ c.message_id }}</strong> <n-tag size="small">{{ t((['failed', 'expired'].includes(c.status) ? 'webhook.status.' : 'mguard.') + c.status) }}</n-tag></div>
            <n-text v-if="c.rule_id" depth="3">{{ c.rule_id }} · {{ t("mguard." + c.target) }}</n-text>
            <p v-if="c.evidence" class="case-text">{{ c.evidence }}</p>
            <n-space align="center"><n-text depth="3">{{ t('mguard.sender') }} {{ c.sender_id }}</n-text>
              <n-button v-if="!c.reviewed" size="tiny" secondary :disabled="busy" @click="review(c)">{{ t(c.status === 'queued' ? 'mguard.stop' : 'mguard.review') }}</n-button>
              <n-text v-else depth="3">{{ t('mguard.reviewed') }}</n-text>
            </n-space>
          </n-list-item>
        </n-list>
      </n-tab-pane>
      <n-tab-pane name="subjects" :tab="t('guardlist.title')">
        <ManagedGuardSubjects v-if="tab==='subjects'" :base="path" :refresh-key="subjectRefresh" />
      </n-tab-pane>
      <n-tab-pane name="audit" :tab="t('mguard.audit')">
        <n-empty v-if="!events.length && !loading" :description="t('mguard.empty')" />
        <n-list v-else><n-list-item v-for="(e,idx) in events" :key="idx">
          <strong v-if="['subject.block.add','subject.block.remove','subject.exempt.add','subject.exempt.remove'].includes(e.event)">{{ t('guardlist.'+e.event.split('.')[1]) }} · {{ t('guardlist.'+e.event.split('.')[2]) }}</strong>
          <strong v-else>{{ e.event.startsWith('policy.') ? t('mguard.policy') : t('mguard.case') }} · {{ t('mguard.' + e.event.split('.')[1]) }}</strong>
          <div class="case-text"><n-text depth="3">{{ e.actor }} · {{ new Date(e.occurred_at*1000).toLocaleString() }}</n-text></div>
        </n-list-item></n-list>
      </n-tab-pane>
    </n-tabs>
    <n-alert v-if="error" type="error" role="status">{{ t(error) }}</n-alert>
    <template #footer><n-space justify="end">
      <n-button :disabled="busy" :loading="loading" @click="refreshTab(tab)">{{ t("mguard.reload") }}</n-button>
      <n-button type="primary" round :disabled="busy" @click="close(false)">{{ t("onboarding.close") }}</n-button>
    </n-space></template>
  </n-modal>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import ManagedGuardSubjects from "./ManagedGuardSubjects.vue";
import { isAxiosError } from "axios";
import type { GuardRule } from "@/api/guard";
import api from "@/api/client";
import { useI18n } from "@/i18n";

type Mode = "off" | "observe" | "delete";
interface Policy { mode: Mode; revision: number; rules: GuardRule[] }
interface Case { id: string; message_id: number; sender_id: number; update_id: number; rule_id: string; target: string; evidence: string; status: string; reviewed: boolean }
interface Event { actor: string; event: string; occurred_at: number }
const props = defineProps<{ community: string; asset: string; name: string; canConfigure: boolean }>();
const emit = defineEmits<{close: []}>();
const { t } = useI18n();
const path = `/v1/communities/${encodeURIComponent(props.community)}/managed-chats/${encodeURIComponent(props.asset)}/guard`;
const policy = ref<Policy|null>(null);
const cases = ref<Case[]>([]);
const events = ref<Event[]>([]);
const tab = ref("policy");
const subjectRefresh = ref(0);
const busy = ref(false);
const loading = ref(false);
const error = ref("");
const saved = ref("");
let sequence = 0;
const choices = (values: string[]) => values.map(value => ({value,label:t("mguard."+value)}));
const dirty = computed(() => !!policy.value && JSON.stringify(policy.value)!==saved.value);
const valid = computed(() => policy.value && policy.value.rules.every(r=>r.value.trim()));
function close(show: boolean) { if (!show && !busy.value) emit("close"); }
function showError(problem: unknown) {
  const code = isAxiosError(problem) ? problem.response?.data?.code : "";
  error.value = ({GUARD_VERSION_CHANGED:"mguard.conflict",GUARD_DELETE_RIGHT_REQUIRED:"mguard.rights",GUARD_RIGHTS_UNAVAILABLE:"mguard.rights",MAIN_WEBHOOK_REQUIRED:"mguard.offline",INVALID_GUARD_POLICY:"mguard.invalid"} as Record<string,string>)[code] || "mguard.error";
}
function adopt(value: Policy) {
  policy.value={mode:value.mode,revision:value.revision,rules:value.rules};saved.value=JSON.stringify(policy.value);
}
async function refreshTab(next: string) {
  if(next==="subjects"){++sequence;loading.value=false;error.value="";subjectRefresh.value++;return;}
  const token=++sequence; loading.value=true; error.value="";
  try {
    if(next==="policy") { const {data}=await api.get<{data:Policy}>(path);if(token===sequence)adopt(data.data); }
    else if(next==="cases"){ const {data}=await api.get<{data:{items:Case[]}}>(path+"/cases");if(token===sequence)cases.value=data.data.items; }
    else {const {data}=await api.get<{data:{items:Event[]}}>(path+"/audit");if(token===sequence)events.value=data.data.items;}
  } catch(e){if(token===sequence)showError(e);}
  finally{if(token===sequence)loading.value=false;}
}
function changeTab(next: string) {
  if (next === "policy" && dirty.value) { ++sequence; loading.value = false; error.value = ""; return; }
  void refreshTab(next);
}
function addRule() {
  if(!policy.value)return;
  let id = 1;while(policy.value.rules.some(r=>r.id==="r"+id))id++;
  policy.value.rules.push({id:"r"+id,target:"message",kind:"keyword",value:"",action:"delete"});
}
async function save() {
  if(!valid.value || busy.value)return;
  busy.value=true;error.value="";
  try{const {data}=await api.put<{data:Policy}>(path,policy.value);adopt(data.data);}
  catch(e){showError(e);}finally{busy.value=false;}
}
async function review(c: Case) {
  if(busy.value)return;busy.value=true;error.value="";
  try{await api.post(path+"/cases/"+encodeURIComponent(c.id)+"/review",{update_id:c.update_id});await refreshTab("cases");}
  catch(e){showError(e);}finally{busy.value=false;}
}
onMounted(()=>refreshTab("policy"));
</script>
<style scoped>
.guard-rule { display: grid; gap: 8px; padding: 12px 0; border-bottom: 1px solid var(--sb-border); }
.guard-rule > .n-button { justify-self: start; }
.case-heading { display: flex; align-items: center; gap: 8px; }
.case-text { overflow-wrap: anywhere; white-space: pre-wrap; margin: 6px 0; }
.n-list { max-height: 40vh; overflow: auto; }
</style>
