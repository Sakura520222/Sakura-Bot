<template>
  <div class="page">
    <header class="page-header">
      <h2 class="page-title">{{ t("ai.pricing.title") }}</h2>
      <p class="page-subtitle">{{ t("ai.pricing.subtitle") }}</p>
    </header>
    <n-alert v-if="error" type="error" class="mt-md">{{ error }}</n-alert>
    <n-card class="mt-md" :title="t('ai.pricing.new')">
      <n-skeleton v-if="loading" text :repeat="4" />
      <n-button v-else-if="!loaded" secondary @click="load()">{{ t("ai.completion.reload") }}</n-button>
      <n-form v-else label-placement="top" :disabled="saving" @submit.prevent="publish">
        <div class="pricing-grid">
          <n-form-item :label="t('ai.completion.model')" required>
            <n-input v-model:value="model" :maxlength="128" placeholder="deepseek-chat" />
          </n-form-item>
          <n-form-item :label="t('ai.pricing.version')" required>
            <n-input v-model:value="version" :maxlength="32" placeholder="2026-11-v1" />
          </n-form-item>
          <n-form-item v-for="key in rateKeys" :key="key" :label="t('ai.pricing.' + key)">
            <n-input-number v-model:value="rates[key]" :min="0" :max="999999" :precision="6" :step="0.1" placeholder="0" />
          </n-form-item>
          <n-form-item :label="t('ai.pricing.reserve')">
            <n-input-number v-model:value="reserve" :min="0.000001" :max="999999" :step="0.001" :precision="6" placeholder="0.005" />
          </n-form-item>
          <n-form-item :label="t('ai.pricing.window')">
            <n-input-number v-model:value="contextWindow" :min="0" :max="2147483647" :precision="0" placeholder="128000" />
          </n-form-item>
        </div>
        <n-space align="center" justify="space-between">
          <n-text depth="3">{{ t("ai.pricing.units") }}</n-text>
          <n-button type="primary" attr-type="submit" :disabled="!valid" :loading="saving">{{ t("ai.pricing.publish") }}</n-button>
        </n-space>
      </n-form>
    </n-card>
    <n-card class="mt-md" size="small" :title="t('ai.pricing.history')">
      <n-empty v-if="!items.length && !loading" :description="t('ai.pricing.empty')" />
      <n-data-table v-else :data="items" :columns="columns" :scroll-x="660" size="small" :bordered="false" />
    </n-card>
    <InferenceReviewPanel class="mt-md" />
    <PaymentReviewPanel class="mt-md" />
  </div>
</template>

<script setup lang="ts">
import { computed, h, onMounted, reactive, ref } from "vue";
import { NButton, useMessage, type DataTableColumns } from "naive-ui";
import { getPublishedModelPrices, publishModelPrice, type PublishedModelPrice } from "@/api/billing";
import { saveError } from "@/composables/autosave";
import { useI18n } from "@/i18n";
import InferenceReviewPanel from "./InferenceReviewPanel.vue";
import PaymentReviewPanel from "./PaymentReviewPanel.vue";

const { t } = useI18n();
const message = useMessage();
const rateKeys = ["input", "output", "cache_read", "cache_write", "reasoning"] as const;
type Rate = typeof rateKeys[number];
const rates = reactive<Record<Rate, number | null>>({ input: null, output: null, cache_read: 0, cache_write: 0, reasoning: 0 });
const reserve = ref<number | null>(0.005);
const contextWindow = ref<number | null>(null);
const model = ref("");
const version = ref("");
const error = ref("");
const loading = ref(true);
const loaded = ref(false);
const saving = ref(false);
const items = ref<PublishedModelPrice[]>([]);
const valid = computed(() => model.value.trim() && version.value.trim() && rates.input !== null && rates.output !== null && reserve.value !== null && reserve.value > 0);
const columns = computed<DataTableColumns<PublishedModelPrice>>(() => [
  { title: t("ai.completion.model"), key: "model", ellipsis: { tooltip: true } },
  { title: t("ai.pricing.version"), key: "price_version" },
  ...(["input", "output"] as const).map(key => ({ title: t("ai.pricing." + key), key, render: (p: PublishedModelPrice) => "$" + (p[`${key}_micros_per_1m`] / 1_000_000).toFixed(6) })),
  { title: "", key: "copy", render: p => h(NButton, { size: "small", secondary: true, disabled: saving.value, onClick: () => draft(p) }, () => t("ai.pricing.copy")) },
]);

function draft(p: PublishedModelPrice) {
  model.value = p.model;
  version.value = "";
  for (const key of rateKeys) rates[key] = p[`${key}_micros_per_1m`] / 1_000_000;
  reserve.value = p.min_reserve_micros / 1_000_000;
  contextWindow.value = p.context_window;
}

function showError(problem: unknown) {
  const e = problem as { response?: {data?: {message?: string}} };
  error.value = e?.response?.data?.message || saveError(problem);
}

async function load(initialize = true) {
  loading.value = true;
  error.value = "";
  try {
    const data = await getPublishedModelPrices();
    items.value = data.items;
    if (initialize && data.configured_model) {
      model.value = data.configured_model;
      const current = data.items.find(p => p.model === data.configured_model);
      if (current) draft(current);
    }
    loaded.value = true;
  } catch (problem) {
    showError(problem);
  } finally {
    loading.value = false;
  }
}

async function publish() {
  if (!valid.value || saving.value) return;
  saving.value = true;
  error.value = "";
  const micros = (usd: number | null) => Math.round((usd || 0) * 1_000_000);
  try {
    await publishModelPrice({ model: model.value.trim(), price_version: version.value.trim(),
      input_micros_per_1m: micros(rates.input), output_micros_per_1m: micros(rates.output),
      cache_read_micros_per_1m: micros(rates.cache_read), cache_write_micros_per_1m: micros(rates.cache_write),
      reasoning_micros_per_1m: micros(rates.reasoning), min_reserve_micros: micros(reserve.value), context_window: contextWindow.value ?? 0 });
    version.value = "";
    message.success(t("ai.pricing.saved"));
    await load(false);
  } catch (problem) {
    showError(problem);
  } finally {
    saving.value = false;
  }
}
onMounted(() => load());
</script>

<style scoped>
.page-title { font-size: 20px; font-weight: 650; color: var(--sb-text); }
.page-subtitle { margin-top: 4px; color: var(--sb-text-muted); }
.pricing-grid { display: grid; gap: 0 16px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 240px), 1fr)); }
.n-input-number { width: 100%; }
</style>
