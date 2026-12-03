<template>
  <n-card size="small" :title="t('pay.review')">
    <template #header-extra
      ><n-button size="small" secondary :loading="busy" @click="load">{{
        t("ai.completion.reload")
      }}</n-button></template
    >
    <n-alert v-if="error" type="error" role="alert">{{ error }}</n-alert>
    <n-empty
      v-if="!busy && !error && !items.length"
      :description="t('pay.no_reviews')"
    />
    <n-list v-else
      ><n-list-item v-for="row in items" :key="row.id">
        <n-space vertical :size="4"
          ><strong
            >{{
              row.kind === "checkout_retirement"
                ? t("pay.retirement.review")
                : row.kind === "paddle_adjustment"
                  ? "Paddle"
                  : row.kind === "stars_history"
                    ? "Telegram Stars"
                    : row.kind
            }} · {{ formatPaymentMicros(row.amount_micros, row.currency) }}</strong
          ><n-text depth="3">{{ row.tenant_id }} · {{ row.id }}</n-text>
          <n-button size="small" secondary @click="open(row)">{{
            t("ai.review.process")
          }}</n-button></n-space
        >
      </n-list-item></n-list
    >
    <n-modal
      :show="!!selected"
      preset="card"
      :title="t('pay.review')"
      style="width: min(96vw, 540px)"
      @update:show="close"
    >
      <n-form label-placement="top" :disabled="busy" @submit.prevent="submit">
        <n-text depth="3">{{ selected?.id }}</n-text>
        <n-form-item :label="t('ai.review.decision')"
          ><n-select v-model:value="action" :options="actions"
        /></n-form-item>
        <n-form-item
          v-if="action === 'confirm_adjustment'"
          :label="t('pay.confirm_amount')"
          ><n-input-number v-model:value="confirmed" :min="0" :precision="2"
        /></n-form-item>
        <n-form-item v-if="requiresEvidence" :label="t('ai.review.reference')"
          ><n-input v-model:value="evidence" placeholder="INV-2026-001"
        /></n-form-item>
        <n-form-item v-if="confirmingRetirement">
          <n-checkbox v-model:checked="retirementConfirmed">
            {{ t("pay.retirement.attestation") }}
          </n-checkbox>
        </n-form-item>
        <n-alert v-if="error" type="error">{{ error }}</n-alert>
        <n-button
          attr-type="submit"
          type="primary"
          :loading="busy"
          :disabled="!canSubmit"
          >{{ t("ai.review.confirm") }}</n-button
        >
      </n-form>
    </n-modal>
  </n-card>
</template>
<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import {
  listFinancialReviews,
  resolveFinancialReview,
  type FinancialReview,
} from "@/api/payments";
import { formatPaymentMicros } from "@/api/billing";
import { useI18n } from "@/i18n";
import { saveError } from "@/composables/autosave";
const { t } = useI18n(),
  items = ref<FinancialReview[]>([]),
  selected = ref<FinancialReview | null>(null),
  action = ref<string | null>(null),
  evidence = ref(""),
  confirmed = ref<number | null>(null),
  retirementConfirmed = ref(false),
  error = ref(""),
  busy = ref(false);
const actions = computed(() => {
  const row = selected.value;
  if (row?.kind === "checkout_retirement") {
    return [{ value: "retirement_reconciled", label: t("pay.action.retirement_reconciled") }];
  }
  return (
    row?.kind === "subscription"
      ? ["honor", "end"]
      : row?.kind === "auto_charge"
        ? ["inspect", "cancel"]
        : row?.tenant_id && row.kind !== "paddle_adjustment" && row.kind !== "stars_history"
          ? ["retry", "confirm_adjustment"]
          : ["retry"]
  ).map((value) => ({ value, label: t("pay.action." + value) }));
});
const confirmingRetirement = computed(() => action.value === "retirement_reconciled");
const requiresEvidence = computed(() =>
  ["honor", "end", "confirm_adjustment", "retirement_reconciled"].includes(action.value || ""),
);
const canSubmit = computed(() =>
  !!action.value &&
  (!requiresEvidence.value || !!evidence.value.trim()) &&
  (action.value !== "confirm_adjustment" || confirmed.value !== null) &&
  (!confirmingRetirement.value || retirementConfirmed.value),
);
function report(e: unknown) {
  error.value =
    (e as { response?: { data?: { message?: string } } })?.response?.data
      ?.message || saveError(e);
}
async function load() {
  busy.value = true;
  error.value = "";
  try {
    items.value = await listFinancialReviews();
  } catch (e) {
    report(e);
  } finally {
    busy.value = false;
  }
}
function open(row: FinancialReview) {
  selected.value = row;
  action.value = null;
  evidence.value = "";
  confirmed.value = null;
  retirementConfirmed.value = false;
  error.value = "";
}
function close(show: boolean) {
  if (!show && !busy.value) selected.value = null;
}
async function submit() {
  if (!selected.value || !action.value || !canSubmit.value || busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await resolveFinancialReview(
      selected.value,
      action.value,
      evidence.value.trim(),
      confirmed.value === null ? undefined : Math.round(confirmed.value * 100),
      confirmingRetirement.value ? retirementConfirmed.value : undefined,
    );
    selected.value = null;
    await load();
  } catch (e) {
    report(e);
  } finally {
    busy.value = false;
  }
}
onMounted(load);
</script>
