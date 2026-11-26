<template>
  <div v-if="session?.is_platform_owner" class="page">
    <header class="page-header">
      <h2 class="page-title">{{ t("ai.pricing.title") }}</h2>
    </header>
    <n-card class="mt-md" :title="t('ai.pricing.configured_rates')">
      <n-alert v-if="error" type="error" class="price-error">
        {{ error }}
        <n-button
          v-if="!loaded || blocked.has(selected)"
          text
          :disabled="loading"
          @click="load"
          >{{ t("ai.completion.reload") }}</n-button
        >
      </n-alert>
      <n-skeleton v-if="loading" text :repeat="4" />
      <n-empty
        v-else-if="loaded && !models.length"
        :description="t('ai.pricing.no_models')"
      >
        <template v-if="session?.is_platform_owner" #extra>
          <n-button size="small" @click="router.push('/ai/models')">{{
            t("ai.pricing.manage_models")
          }}</n-button>
        </template>
      </n-empty>
      <n-form
        v-else-if="loaded"
        label-placement="top"
        :disabled="saving"
        @submit.prevent="save"
      >
        <n-form-item :label="t('ai.completion.model')">
          <n-select
            :value="selected || null"
            :options="options"
            filterable
            :placeholder="t('ai.pricing.select_model')"
            @update:value="choose"
          />
        </n-form-item>
        <n-text v-if="missingModel" type="warning">{{
          t("ai.pricing.model_missing")
        }}</n-text>
        <template v-if="form">
          <p class="price-note">
            {{
              priced
                ? t("ai.pricing.current_hint")
                : t("ai.pricing.unpriced_hint")
            }}
          </p>
          <div class="pricing-grid">
            <n-form-item
              v-for="key in primaryRates"
              :key="key"
              :label="t('ai.pricing.' + key)"
              required
            >
              <n-input-number
                v-model:value="form[key]"
                :min="0"
                :max="999999"
                :precision="6"
                :step="0.1"
                placeholder="0"
              />
            </n-form-item>
          </div>
          <n-collapse>
            <n-collapse-item name="advanced" :title="t('ai.pricing.advanced')">
              <div class="pricing-grid">
                <n-form-item
                  v-for="key in extraRates"
                  :key="key"
                  :label="t('ai.pricing.' + key)"
                >
                  <n-input-number
                    v-model:value="form[key]"
                    :min="0"
                    :max="999999"
                    :precision="6"
                    :step="0.1"
                    placeholder="0"
                  />
                </n-form-item>
                <n-form-item :label="t('ai.pricing.reserve')">
                  <n-input-number
                    v-model:value="form.reserve"
                    :min="0.000001"
                    :max="999999"
                    :step="0.001"
                    :precision="6"
                  />
                </n-form-item>
                <n-form-item :label="t('ai.pricing.window')">
                  <n-input-number
                    v-model:value="form.window"
                    :min="0"
                    :max="2147483647"
                    :precision="0"
                    placeholder="0"
                  />
                </n-form-item>
              </div>
              <n-text depth="3">{{ t("ai.pricing.units") }}</n-text>
            </n-collapse-item>
          </n-collapse>
          <n-button
            class="mt-md"
            type="primary"
            attr-type="submit"
            :disabled="!canSave"
            :loading="saving"
          >
            {{ t("ai.pricing.save") }}
          </n-button>
        </template>
      </n-form>
    </n-card>
    <InferenceReviewPanel class="mt-md" />
    <PaymentReviewPanel class="mt-md" />
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMessage } from "naive-ui";
import {
  getConfiguredPriceModels,
  getPublishedModelPrices,
  publishModelPrice,
  type ConfiguredPriceModel,
  type ModelPriceInput,
  type PublishedModelPrice,
} from "@/api/billing";
import { useAuthSession } from "@/api/auth";
import { useI18n } from "@/i18n";
import InferenceReviewPanel from "./InferenceReviewPanel.vue";
import PaymentReviewPanel from "./PaymentReviewPanel.vue";

const { t } = useI18n(),
  { session } = useAuthSession(),
  message = useMessage();
const route = useRoute(),
  router = useRouter();
const primaryRates = ["input", "output"] as const;
const extraRates = ["cache_read", "cache_write", "reasoning"] as const;
const rateKeys = [...primaryRates, ...extraRates] as const;
type Fields = Record<
  (typeof rateKeys)[number] | "reserve" | "window",
  number | null
>;
const models = ref<ConfiguredPriceModel[]>([]);
const prices = ref(new Map<string, PublishedModelPrice>());
const blocked = ref(new Set<string>());
const baselines = new Map<string, PublishedModelPrice | undefined>();
const requests = new Map<string, { fingerprint: string; key: string }>();
const preferred = ref("");
const drafts = ref(new Map<string, Fields>());
const selected = ref(""),
  missingModel = ref(false),
  loaded = ref(false),
  loading = ref(false),
  saving = ref(false),
  error = ref("");
const options = computed(() =>
  models.value.map((m) => ({
    value: m.model,
    label: m.sources?.length
      ? m.model + " · " + m.sources.join(" / ")
      : m.model,
  })),
);
const priced = computed(() => prices.value.has(selected.value));
const form = computed(() => drafts.value.get(selected.value));

function fields(price?: ModelPriceInput): Fields {
  if (!price)
    return {
      input: null,
      output: null,
      cache_read: 0,
      cache_write: 0,
      reasoning: 0,
      reserve: 0.005,
      window: 0,
    };
  const dollars = (micros: number) => micros / 1_000_000;
  return {
    input: dollars(price.input_micros_per_1m),
    output: dollars(price.output_micros_per_1m),
    cache_read: dollars(price.cache_read_micros_per_1m),
    cache_write: dollars(price.cache_write_micros_per_1m),
    reasoning: dollars(price.reasoning_micros_per_1m),
    reserve: dollars(price.min_reserve_micros),
    window: price.context_window,
  };
}
function select(model: string) {
  const exists = models.value.some((m) => m.model === model);
  selected.value = exists ? model : "";
  missingModel.value = !!model && !exists;
  if (exists && !drafts.value.has(model)) {
    const price = prices.value.get(model);
    baselines.set(model, price);
    drafts.value.set(model, fields(price));
  }
}
function fromRoute() {
  const query = route.query.model;
  select(
    typeof query === "string"
      ? query
      : preferred.value || models.value[0]?.model || "",
  );
}
function choose(model: string) {
  select(model);
  error.value = blocked.value.has(model) ? t("ai.pricing.conflict") : "";
  void router.replace({
    name: "AdminPricing",
    query: { ...route.query, model },
  });
}
watch(
  () => route.query.model,
  () => {
    if (loaded.value) fromRoute();
  },
);
const canSave = computed(() => {
  const draft = form.value;
  if (!draft || saving.value || blocked.value.has(selected.value)) return false;
  if (
    !primaryRates.every((k) => draft[k] !== null) ||
    draft.reserve === null ||
    draft.reserve <= 0
  )
    return false;
  const original = baselines.get(selected.value);
  const existing = fields(original);
  const keys: (keyof Fields)[] = [...rateKeys, "reserve", "window"];
  return !original || keys.some((k) => (draft[k] ?? 0) !== (existing[k] ?? 0));
});
async function load() {
  if (session.value?.is_platform_owner !== true || loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    const [catalog, data] = await Promise.all([
      getConfiguredPriceModels(),
      getPublishedModelPrices(),
    ]);
    const current = new Map<string, PublishedModelPrice>();
    for (const price of data.items)
      if (!current.has(price.model)) current.set(price.model, price);
    models.value = catalog;
    prices.value = current;
    if (blocked.value.has(selected.value)) {
      drafts.value.delete(selected.value);
      blocked.value.delete(selected.value);
      requests.delete(selected.value);
    }
    preferred.value = catalog.some((m) => m.model === data.configured_model)
      ? data.configured_model
      : "";
    loaded.value = true;
    fromRoute();
  } catch {
    error.value = t("ai.pricing.load_failed");
  } finally {
    loading.value = false;
  }
}
async function save() {
  const f = form.value,
    model = selected.value;
  if (
    !f ||
    !canSave.value ||
    !model ||
    session.value?.is_platform_owner !== true
  )
    return;
  saving.value = true;
  error.value = "";
  const micros = (value: number | null) => Math.round((value || 0) * 1_000_000);
  const price: ModelPriceInput = {
    model,
    input_micros_per_1m: micros(f.input),
    output_micros_per_1m: micros(f.output),
    cache_read_micros_per_1m: micros(f.cache_read),
    cache_write_micros_per_1m: micros(f.cache_write),
    reasoning_micros_per_1m: micros(f.reasoning),
    min_reserve_micros: micros(f.reserve),
    context_window: f.window || 0,
  };
  const current = baselines.get(model);
  const fingerprint = JSON.stringify([current?.price_version || "", price]);
  let operation = requests.get(model);
  if (!operation || operation.fingerprint !== fingerprint) {
    operation = {
      fingerprint,
      key: Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) =>
        b.toString(16).padStart(2, "0"),
      ).join(""),
    };
    requests.set(model, operation);
  }
  try {
    const result = await publishModelPrice(price, operation.key, current);
    if (result?.model === model && result.price_version) {
      prices.value.set(model, result);
      baselines.set(model, result);
      drafts.value.set(model, fields(result));
    } else {
      blocked.value.add(model);
      await load();
      if (blocked.value.has(model)) return;
    }
    requests.delete(model);
    message.success(t("ai.pricing.saved_current"));
  } catch (e) {
    const status = (e as { response?: { status?: number } })?.response?.status;
    if (status === 409 || status === 412) {
      blocked.value.add(model);
      error.value = t("ai.pricing.conflict");
    } else error.value = t("ai.pricing.save_failed");
  } finally {
    saving.value = false;
  }
}
onMounted(load);
</script>
<style scoped>
.page-title {
  font-size: 20px;
  font-weight: 650;
  color: var(--sb-text);
}
.price-note,
.price-error {
  margin: 0 0 14px;
}
.price-note {
  color: var(--sb-text-2);
}
.pricing-grid {
  display: grid;
  gap: 0 16px;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 240px), 1fr));
}
.n-input-number {
  width: 100%;
}
</style>
