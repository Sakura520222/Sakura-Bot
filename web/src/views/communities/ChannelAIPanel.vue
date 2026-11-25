<template>
  <n-space vertical>
    <n-skeleton v-if="loading" text :repeat="3" />
    <n-alert v-if="error" type="error" role="status">{{ error }}</n-alert>
    <n-button v-if="error" size="small" secondary :disabled="busy" @click="load">{{ t("ai.completion.reload") }}</n-button>
    <template v-if="state && !loading">
      <n-form v-if="state.can_manage" label-placement="top" :disabled="busy" @submit.prevent="save">
        <n-space>
          <n-checkbox v-model:checked="summary">{{ t("channelAi.summary") }}</n-checkbox>
          <n-checkbox v-model:checked="assistant">{{ t("channelAi.question") }}</n-checkbox>
        </n-space>
        <template v-if="summary || assistant">
          <n-form-item :label="t('ai.completion.source')" class="mt-md">
            <n-select v-model:value="source" :options="options" />
          </n-form-item>
          <n-form-item v-if="source && source !== 'platform'" :label="t('ai.completion.model')">
            <n-input v-model:value="model" placeholder="deepseek-chat" />
          </n-form-item>
          <n-text depth="3">{{ t("channelAi.disclosure") }}</n-text>
        </template>
        <n-space justify="end"><n-button size="small" secondary attr-type="submit" :disabled="!dirty || !valid" :loading="saving">{{ t("channelAi.save") }}</n-button></n-space>
      </n-form>
      <template v-if="state.summary_enabled || state.assistant_enabled">
        <n-divider v-if="state.can_manage" />
        <n-tabs v-model:value="operation" type="line" :animated="false" @update:value="answer = null">
          <n-tab-pane v-if="state.summary_enabled" name="summary" :disabled="running" :tab="t('channelAi.summary')">
            <n-form-item :label="t('channelAi.limit')">
              <n-input-number v-model:value="limit" :min="1" :max="50" :precision="0" :disabled="busy" />
            </n-form-item>
          </n-tab-pane>
          <n-tab-pane v-if="state.assistant_enabled" name="question" :disabled="running" :tab="t('channelAi.question')">
            <n-input v-model:value="question" type="textarea" :autosize="{minRows:2,maxRows:6}" :disabled="busy" :placeholder="t('ai.completion.promptHint')" />
          </n-tab-pane>
        </n-tabs>
        <n-text v-if="state.byok" depth="3">{{ state.model }} · {{ t("ai.completion.byok") }}</n-text>
        <n-text v-else-if="state.platform_price" depth="3">{{ state.model }} · {{ t("ai.completion.rate", {
          input: formatMicrosUSD(state.platform_price.input_micros_per_1m), output: formatMicrosUSD(state.platform_price.output_micros_per_1m),
        }) }}</n-text>
        <n-button type="primary" :loading="running" :disabled="busy || dirty || !canRun" @click="run">
          {{ t(operation === "summary" ? "channelAi.generate" : "channelAi.ask") }}
        </n-button>
      </template>
      <n-empty v-else-if="!state.can_manage" :description="t('channelAi.disabled')" />
      <div v-if="answer" aria-live="polite">
        <p class="answer">{{ answer.completion.content }}</p>
        <n-text depth="3">{{ t("channelAi." + answer.retrieval) }} · {{ t("ai.completion.cost", {model: answer.completion.model, cost: formatMicrosUSD(answer.completion.settlement.total_cost_micros)}) }}</n-text>
        <n-space :size="8" wrap>
          <template v-for="item in answer.sources" :key="item.message_id">
            <a v-if="item.url" :href="item.url" target="_blank" rel="noopener noreferrer">#{{ item.message_id }}</a>
            <span v-else>#{{ item.message_id }}</span>
          </template>
        </n-space>
      </div>
    </template>
  </n-space>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from "vue";
import { isAxiosError } from "axios";
import { useI18n } from "@/i18n";
import { formatMicrosUSD, listBYOKCredentials, type BYOKCredentialItem } from "@/api/billing";
import { getChannelAI, saveChannelAI, runChannelAI, type ChannelAIState, type ChannelAIAnswer } from "@/api/onboarding";
import { saveError } from "@/composables/autosave";
const props = defineProps<{community: string;asset: string}>();
const {t} = useI18n();
const controller = new AbortController();
const state = ref<ChannelAIState | null>(null);
const credentials = ref<BYOKCredentialItem[]>([]);
const loading = ref(false), saving = ref(false), running = ref(false);
const busy = computed(()=>loading.value || saving.value || running.value);
const error = ref("");
const source = ref<string | null>(null), model = ref("");
const summary = ref(false), assistant = ref(false);
const operation = ref<"summary" | "question">("summary");
const limit = ref<number | null>(20), question = ref("");
const answer = ref<ChannelAIAnswer | null>(null);
const options = computed(() => [
  ...(state.value?.platform_price ? [{label:t("ai.completion.platform",{model:state.value.platform_price.model}),value:"platform"}] : []),
  ...credentials.value.filter(v=>v.enabled).map(v=>({label:v.name,value:v.id})),
]);
const draftModel = computed(() => source.value === "platform" ? state.value?.platform_price?.model || "" : model.value.trim());
const dirty = computed(() => state.value?.can_manage && (summary.value!==state.value.summary_enabled || assistant.value!==state.value.assistant_enabled ||
  ((summary.value||assistant.value) && ((source.value==="platform" ? "" : source.value)!==(state.value.credential_id || "") || draftModel.value!==state.value.model))));
const valid = computed(() => (!summary.value && !assistant.value) || (source.value && draftModel.value && options.value.some(v=>v.value===source.value)));
const canRun = computed(() => state.value && (state.value.byok || state.value.platform_price?.model===state.value.model) &&
  (operation.value==="summary" ? state.value.summary_enabled && limit.value : state.value.assistant_enabled && question.value.trim()));
function apply(s:ChannelAIState) {
  state.value=s; summary.value=s.summary_enabled; assistant.value=s.assistant_enabled;
  source.value=s.byok ? s.credential_id || null : s.platform_price ? "platform" : null;
  model.value=s.byok ? s.model : "";
  if (operation.value==="summary" && !s.summary_enabled) operation.value="question";
  if (operation.value==="question" && !s.assistant_enabled) operation.value="summary";
}
function report(problem:unknown){
  if (!controller.signal.aborted) error.value=(isAxiosError(problem) && problem.response?.data?.message) || saveError(problem);
}
async function load(){
  loading.value=true; error.value=""; answer.value=null;
  try {
    const s=await getChannelAI(props.community,props.asset,controller.signal);apply(s);
    if(s.can_manage) {
      try { credentials.value=(await listBYOKCredentials()).items; }
      catch (problem) { report(problem); }
      if(!source.value && !s.byok) source.value=options.value[0]?.value || null;
    }
  } catch(problem){report(problem)} finally{loading.value=false}
}
async function save(){
  if(!state.value || !dirty.value || !valid.value || busy.value)return;
  saving.value=true; error.value="";answer.value=null;
  try {
    apply(await saveChannelAI(props.community,props.asset,{version:state.value.version,summary_enabled:summary.value,
      assistant_enabled:assistant.value,model:draftModel.value,credential_id:source.value==="platform" ? "" : source.value || ""},controller.signal));
  } catch(problem){report(problem)} finally{saving.value=false}
}
async function run(){
  if(!state.value || busy.value || dirty.value || !canRun.value)return;
  running.value=true; error.value=""; answer.value=null;
  try {
    const key=Array.from(crypto.getRandomValues(new Uint8Array(16)),v=>v.toString(16).padStart(2,"0")).join("");
    answer.value=await runChannelAI(props.community,props.asset,operation.value,{
      version:state.value.version,price_version:state.value.byok ? undefined : state.value.platform_price?.price_version,
      ...(operation.value==="summary" ? {limit:limit.value ?? 20} : {question:question.value.trim()}),
    },key,controller.signal);
  } catch(problem){report(problem)} finally{running.value=false}
}
onMounted(load);
onUnmounted(()=>controller.abort());
</script>

<style scoped>
.answer { white-space:pre-wrap; overflow-wrap:anywhere; color:var(--sb-text); }
</style>
