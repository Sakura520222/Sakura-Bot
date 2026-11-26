<template>
  <n-card size="small" :title="t('ai.review.title')">
    <template #header-extra><n-button size="small" secondary :loading="loading" @click="load(false)">{{ t("ai.completion.reload") }}</n-button></template>
    <n-alert v-if="loadError" type="error">{{ loadError }}</n-alert>
    <n-empty v-else-if="!loading && !items.length" :description="t('ai.review.empty')" />
    <n-data-table v-else :loading="loading" :data="items" :columns="columns" :row-key="reviewKey" :scroll-x="740" size="small" :bordered="false" />
    <n-button v-if="next" secondary size="small" :loading="loading" @click="load(true)">{{ t("ai.review.more") }}</n-button>
  </n-card>
  <n-modal :show="selected !== null" preset="card" :title="t('ai.review.process')" style="width: min(560px, 95vw)" :mask-closable="!saving" @update:show="close">
    <template v-if="selected">
      <n-text depth="3">{{ t("ai.review.id") }} · {{ selected.id }}</n-text>
      <n-form label-placement="top" class="mt-md" :disabled="saving" @submit.prevent="submit">
        <n-form-item :label="t('ai.review.decision')" required>
          <n-select v-model:value="action" :options="options" />
        </n-form-item>
        <n-form-item :label="t('ai.review.reference')" required>
          <n-input v-model:value="reference" :maxlength="128" placeholder="INV-2026-001" />
        </n-form-item>
        <template v-if="action === 'settle'">
          <template v-if="selected.needs_price_version">
            <n-form-item :label="t('ai.review.applicable_price')" required>
              <n-select v-model:value="version" :options="quoteOptions" :loading="quoteLoading" :disabled="!quoteOptions.length || quoteLoading"
                :placeholder="t('ai.review.choose_price')" />
            </n-form-item>
            <n-alert v-if="quoteFailed" type="error">
              {{ t("ai.review.quote_error") }} <n-button text @click="loadQuotes">{{ t("ai.completion.reload") }}</n-button>
            </n-alert>
            <n-text v-else-if="!quoteLoading && !quoteOptions.length" depth="3">{{ t("ai.review.no_quote") }}</n-text>
          </template>
          <n-text depth="3">{{ t("ai.review.usage") }}</n-text>
          <div class="counts">
            <n-form-item v-for="key in usageKeys" :key="key" :label="t('ai.review.' + key)" :required="key === 'input' || key === 'output'">
              <n-input-number v-model:value="counts[key]" :min="0" :max="1000000000" :precision="0" />
            </n-form-item>
          </div>
        </template>
        <n-alert v-if="error" type="error" class="mb-md">{{ error }}</n-alert>
        <n-space justify="end">
          <n-button :disabled="saving" @click="close(false)">{{ t("ai.review.cancel") }}</n-button>
          <n-button attr-type="submit" type="primary" :disabled="!valid" :loading="saving">{{ t("ai.review.confirm") }}</n-button>
        </n-space>
      </n-form>
    </template>
  </n-modal>
</template>

<script setup lang="ts">
import { computed, h, onMounted, reactive, ref, watch } from "vue";
import { NButton, useMessage, type DataTableColumns } from "naive-ui";
import { getInferenceReviews, getInferenceReviewPrices, formatMicrosUSD, reconcileInference, type ReviewPrice, type InferenceReview, type Reconciliation } from "@/api/billing";
import { saveError } from "@/composables/autosave";
import { useI18n } from "@/i18n";

const { t } = useI18n();
const reviewKey = (row: InferenceReview) => row.id;
const message = useMessage();
const loading = ref(false);
const saving = ref(false);
const loadError = ref("");
const error = ref("");
const items = ref<InferenceReview[]>([]);
const selected = ref<InferenceReview | null>(null);
const next = ref("");
const action = ref<Reconciliation["action"] | null>(null);
const reference = ref("");
const version = ref<string | null>(null);
const quotes = ref<ReviewPrice[]>([]);
const quoteFailed=ref(false),quoteLoading=ref(false);
let quoteRequest=0;
const quoteOptions=computed(()=>quotes.value.map(p=>({
 value:p.price_version,
 label:p.model+" · "+p.created_at+" UTC · "+t("ai.completion.rate",{input:formatMicrosUSD(p.input_micros_per_1m),output:formatMicrosUSD(p.output_micros_per_1m)}),
})));
async function loadQuotes(){
 const request=++quoteRequest,item=selected.value;
 quotes.value=[];version.value=null;quoteFailed.value=false;quoteLoading.value=false;
 if(!item?.needs_price_version || action.value!=="settle")return;
 quoteLoading.value=true;
 try{const result=await getInferenceReviewPrices(item.id);if(request===quoteRequest)quotes.value=result}
 catch{if(request===quoteRequest)quoteFailed.value=true}finally{if(request===quoteRequest)quoteLoading.value=false}
}
watch([()=>selected.value?.id,action],loadQuotes);
const usageKeys = ["input", "output", "cache_read", "cache_write", "reasoning", "image", "audio"] as const;
const counts = reactive<Record<typeof usageKeys[number],number | null>>({input: null, output: null, cache_read: 0, cache_write: 0, reasoning: 0, image: 0, audio: 0});
const options = computed(() => ["waive", "settle"].map(value => ({value, label: t("ai.review." + value)})));
const valid = computed(() => selected.value && /^[a-zA-Z0-9][a-zA-Z0-9._/:-]{0,127}$/.test(reference.value.trim()) && (action.value === "waive" ||
  (action.value === "settle" && counts.input !== null && counts.output !== null && counts.input + counts.output > 0 && (!selected.value.needs_price_version || quotes.value.some(p=>p.price_version===version.value)))));
const columns = computed<DataTableColumns<InferenceReview>>(() => [
  { title: t("ai.review.id"), key: "id", ellipsis: {tooltip: true} },
  { title: t("ai.review.tenant"), key: "tenant_id", ellipsis: {tooltip:true} },
  { title: t("ai.completion.model"), key: "model", render: r => r.model || "BYOK" },
  { title: t("ai.review.created"), key: "created_at" },
  { title: "", key: "action", width: 85, render: r => h(NButton,{size:"small",secondary:true,onClick:()=>open(r)},()=>t("ai.review.process")) },
]);

function errorText(problem: unknown) {
  return (problem as {response?: {data?: {message?: string}}})?.response?.data?.message || saveError(problem);
}
async function load(append: boolean) {
  if (loading.value) return;
  loading.value = true;
  loadError.value = "";
  try {
    const data = await getInferenceReviews(append ? next.value : "");
    items.value = append ? [...items.value,...data.items] : data.items;
    next.value = data.next;
  } catch (problem) { loadError.value = errorText(problem); }
  finally { loading.value = false; }
}
function open(item: InferenceReview) {
  selected.value = item;
  error.value = reference.value = "";
  version.value = null;
  action.value = null;
  for (const key of usageKeys) counts[key] = key === "input" || key === "output" ? null : 0;
}
function close(show: boolean) {
  if (!show && !saving.value) selected.value = null;
}
async function submit() {
  if (!valid.value || !action.value || !selected.value || saving.value) return;
  saving.value = true;
  error.value = "";
  try {
    const body: Reconciliation = {action: action.value, evidence_ref: reference.value.trim()};
    if (body.action === "settle") {
      body.usage = Object.fromEntries(usageKeys.map(key => [key+"_tokens", counts[key] ?? 0]));
      if (selected.value.needs_price_version && version.value) body.price_version = version.value;
    }
    await reconcileInference(selected.value.id, body);
    selected.value = null;
    message.success(t("ai.review.done"));
    await load(false);
  } catch (problem) { error.value = errorText(problem); }
  finally { saving.value = false; }
}
onMounted(() => load(false));
</script>

<style scoped>
.counts { display: grid; grid-template-columns: repeat(auto-fit,minmax(min(100%,190px),1fr)); column-gap: 16px; margin-top: 12px; }
.n-input-number { width:100%; }
</style>
