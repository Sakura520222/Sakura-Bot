<template>
  <n-spin :show="loading">
    <n-space vertical>
      <n-alert v-if="!enabled" type="info">{{ t("ai.completion.disabled") }}</n-alert>
      <n-alert v-if="error" type="error" role="alert">{{ error }}</n-alert>
      <n-button v-if="loadFailed || error" secondary size="small" @click="reload">{{ t("ai.completion.reload") }}</n-button>
      <n-empty v-if="!loading && !loadFailed && !options.length" :description="t('ai.completion.empty')">
        <template #extra><router-link to="/ai/models">{{ t("ai.completion.credentials") }}</router-link></template>
      </n-empty>
      <n-form v-if="options.length" label-placement="top" :disabled="busy || !enabled" @submit.prevent="send">
        <n-form-item :label="t('ai.completion.source')">
          <n-select v-model:value="source" :options="options" />
        </n-form-item>
        <n-form-item v-if="source && source !== 'platform'" :label="t('ai.completion.model')">
          <n-input v-model:value="model" placeholder="deepseek-chat" />
        </n-form-item>
        <n-form-item :label="t('ai.completion.prompt')">
          <n-input v-model:value="prompt" type="textarea" :autosize="{ minRows: 3, maxRows: 10 }" :placeholder="t('ai.completion.promptHint')" />
        </n-form-item>
        <n-space justify="space-between" align="center" wrap>
          <n-text depth="3" v-if="source === 'platform' && price">{{ t("ai.completion.rate", {
            input: formatMicrosUSD(price.input_micros_per_1m), output: formatMicrosUSD(price.output_micros_per_1m),
          }) }}</n-text>
          <n-text depth="3" v-else>{{ t("ai.completion.byok") }}</n-text>
          <n-button attr-type="submit" type="primary" :loading="busy" :disabled="!canSend">{{ t("ai.completion.send") }}</n-button>
        </n-space>
      </n-form>
      <div v-if="result" aria-live="polite">
        <n-divider />
        <n-text depth="3">{{ t("ai.completion.cost", { model: result.model, cost: formatMicrosUSD(result.settlement.total_cost_micros) }) }}</n-text>
        <n-alert v-if="finishNotice" type="warning">{{ finishNotice }}</n-alert>
        <p class="answer">{{ result.content }}</p>
        <n-space v-if="refs.length" wrap :size="8">
          <n-button v-for="(item,i) in refs" :key="item.source_id+':'+item.message_id" size="small" secondary @click="openCitation(item)">
            [S{{ i+1 }}] {{ item.source_name }} · #{{ item.message_id }}
          </n-button>
        </n-space>
        <n-text v-if="excerpt" class="answer" tag="p">{{ excerpt }}</n-text>
      </div>
    </n-space>
  </n-spin>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import {askShared,citation,type SharedRef} from "@/api/shared-knowledge";
import { useI18n } from "@/i18n";
import { completeTenantPrompt, formatMicrosUSD, getPlatformModelPrice, listBYOKCredentials, type BYOKCredentialItem, type PlatformModelPrice, type TenantCompletion } from "@/api/billing";
import { saveError } from "@/composables/autosave";

const props = defineProps<{ enabled: boolean; sharedSources?:string[] }>();
const emit = defineEmits<{ settled: []; "sources-changed": [] }>();
const { t } = useI18n();
const credentials = ref<BYOKCredentialItem[]>([]);
const price = ref<PlatformModelPrice | null>(null);
const source = ref<string | null>(null);
const model = ref("");
const prompt = ref("");
const loading = ref(true);
const loadFailed = ref(false);
const busy = ref(false);
const error = ref("");
const sourcesChanged = ref(false);
const result = ref<TenantCompletion | null>(null);
const finishNotice = computed(() => {
  const reason = result.value?.finish_reason;
  return reason === "length" || reason === "content_filter" ? t(`ai.completion.finish.${reason}`) : "";
});
const refs=ref<SharedRef[]>([]),excerpt=ref("");
const sharedSelection = computed(() => props.sharedSources?.join(",") ?? null);
let controller: AbortController | undefined;
let citationController:AbortController | undefined;
function clearMaterial() {
  result.value = null;
  refs.value = [];
  excerpt.value = "";
}
watch(sharedSelection, () => {
  controller?.abort();
  citationController?.abort();
  clearMaterial();
});
function report(problem: unknown) {
  error.value = errorMessage(problem);
  const code = (problem as { response?: { data?: { code?: string } } })?.response?.data?.code;
  sourcesChanged.value = props.sharedSources !== undefined &&
    (code === "SHARED_SOURCE_UNAVAILABLE" || code === "SHARED_EVIDENCE_CHANGED");
  if (sourcesChanged.value) {
    clearMaterial();
    emit("sources-changed");
  }
}
function reload() {
  if (sourcesChanged.value) emit("sources-changed");
  else void load();
}
async function openCitation(item: SharedRef) {
  citationController?.abort();
  const request = new AbortController();
  const selection = sharedSelection.value;
  citationController = request;
  excerpt.value = "";
  const current = () => !request.signal.aborted && sharedSelection.value === selection;
  try {
    const data = await citation(item, request.signal);
    if (current()) excerpt.value = data.text || "";
  } catch (problem) {
    if (!current()) return;
    report(problem);
    const status = (problem as { response?: { status?: number } })?.response?.status;
    if (status === 403 || status === 404 || status === 409) clearMaterial();
  }
}
const options = computed(() => [
  ...(price.value ? [{ label: t("ai.completion.platform", { model: price.value.model }), value: "platform" }] : []),
  ...credentials.value.filter(c => c.enabled).map(c => ({ label: c.name, value: c.id })),
]);
const canSend = computed(() => props.enabled && (!props.sharedSources || props.sharedSources.length>0) && !busy.value && source.value && prompt.value.trim() &&
  (source.value === "platform" || model.value.trim()));

async function load() {
  loading.value = true;
  loadFailed.value = false;
  error.value = "";
  sourcesChanged.value = false;
  const [p, list] = await Promise.allSettled([getPlatformModelPrice(), listBYOKCredentials()]);
  price.value = p.status === "fulfilled" ? p.value : null;
  credentials.value = list.status === "fulfilled" ? list.value.items : [];
  if (!options.value.some(option => option.value === source.value)) source.value = options.value[0]?.value ?? null;
  for (const response of [p, list]) {
    if (response.status === "rejected") {
      loadFailed.value = true;
      error.value = errorMessage(response.reason);
      break;
    }
  }
  loading.value = false;
}

function errorMessage(problem: unknown) {
  const e = problem as { response?: { data?: { message?: string } } };
  return e?.response?.data?.message || saveError(problem) || t("ai.completion.failed");
}

async function send() {
  if (!canSend.value || !source.value) return;
  busy.value = true;
  error.value = "";
  sourcesChanged.value = false;
  clearMaterial();
  citationController?.abort();
  const request = new AbortController();
  const selection = sharedSelection.value;
  const sources = props.sharedSources?.slice();
  controller = request;
  const current = () => !request.signal.aborted && sharedSelection.value === selection;
  try {
    const key = Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, "0")).join("");
    const route = source.value === "platform" ? { model: price.value?.model, price_version: price.value?.price_version } : { credential_id: source.value, model: model.value.trim() };
    if (sources) {
      const answer = await askShared({ prompt: prompt.value, ...route, sources }, key, request.signal);
      if (current()) {
        result.value = answer.completion;
        refs.value = answer.sources;
      }
    } else {
      const answer = await completeTenantPrompt({ prompt: prompt.value, ...route }, key, request.signal);
      if (current()) result.value = answer;
    }
  } catch (problem) {
    if (current()) report(problem);
  } finally {
    if (current()) emit("settled");
    busy.value = false;
  }
}
onMounted(load);
onBeforeUnmount(() => {controller?.abort();citationController?.abort()});
</script>

<style scoped>
.answer { white-space: pre-wrap; overflow-wrap: anywhere; color: var(--sb-text); }
</style>
