<template>
  <n-card size="small" :title="t('platform.reconciliation.title')">
    <n-space vertical :size="16">
      <n-form label-placement="top" @submit.prevent="load">
        <n-grid cols="1 s:2" responsive="screen" :x-gap="16">
          <n-form-item-gi :label="t('pay.from')">
            <n-input
              v-model:value="from"
              placeholder="YYYY-MM-DD"
              :input-props="{ 'aria-label': t('pay.from') }"
            />
          </n-form-item-gi>
          <n-form-item-gi :label="t('pay.to')">
            <n-input
              v-model:value="to"
              placeholder="YYYY-MM-DD"
              :input-props="{ 'aria-label': t('pay.to') }"
            />
          </n-form-item-gi>
        </n-grid>
        <n-space align="center">
          <n-button attr-type="submit" type="primary" :disabled="!validRange" :loading="loading">
            {{ t("platform.reconciliation.query") }}
          </n-button>
          <n-button v-if="report && section !== 'late_provider_events'" :loading="exporting" :disabled="loading" @click="download">
            {{ t("pay.download") }}
          </n-button>
        </n-space>
      </n-form>
      <n-alert v-if="error" type="error">{{ error }}</n-alert>
      <template v-if="report">
        <n-text depth="3">
          {{ t("platform.reconciliation.snapshot", { from: report.from, to: report.to, time: formattedSnapshot }) }}
        </n-text>
        <n-grid cols="1 s:3" responsive="screen" :x-gap="16" :y-gap="12">
          <n-gi><n-statistic :label="t('platform.reconciliation.accounts')" :value="report.wallets.count" /></n-gi>
          <n-gi><n-statistic :label="t('platform.reconciliation.balance')" :value="money(report.wallets.balance_micros, 'USD')" /></n-gi>
          <n-gi><n-statistic :label="t('platform.reconciliation.reserved')" :value="money(report.wallets.reserved_micros, 'USD')" /></n-gi>
        </n-grid>
        <n-tabs v-model:value="section" type="line">
          <n-tab v-for="item in sections" :key="item" :name="item">
            {{ t("platform.reconciliation." + item) }}
          </n-tab>
        </n-tabs>
        <n-text depth="3">{{ t("platform.reconciliation.basis." + section) }}</n-text>
        <template v-if="section === 'late_provider_events'">
          <n-data-table
            v-if="lateEvents.length"
            size="small"
            :columns="lateColumns"
            :data="lateEvents"
            :row-key="receiptRowKey"
            :scroll-x="790"
            :pagination="lateEvents.length > 12 ? { pageSize: 12 } : false"
          />
          <n-empty v-else :description="t('platform.reconciliation.empty')" />
        </template>
        <n-data-table
          v-else-if="groupRows.length"
          size="small"
          :columns="columns"
          :data="groupRows"
          :row-key="rowKey"
          :scroll-x="section === 'ledger' ? 510 : 790"
          :pagination="groupRows.length > 12 ? { pageSize: 12 } : false"
        />
        <n-empty v-else :description="t('platform.reconciliation.empty')" />
      </template>
    </n-space>
  </n-card>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import type { DataTableColumns } from "naive-ui";
import {
  downloadPlatformReconciliation,
  getPlatformReconciliation,
  type LateProviderEvent,
  type PlatformReconciliation,
  type ReconciliationGroup,
} from "@/api/payments";
import { saveError } from "@/composables/autosave";
import { useI18n } from "@/i18n";

const { t, locale } = useI18n();
const sections = ["orders", "ledger", "adjustments", "late_provider_events"] as const;
const section = ref<(typeof sections)[number]>("orders");
const today = new Date();
const first = new Date(today);
first.setUTCDate(first.getUTCDate() - 29);
const from = ref(first.toISOString().slice(0, 10));
const to = ref(today.toISOString().slice(0, 10));
const report = ref<PlatformReconciliation | null>(null);
const error = ref("");
const loading = ref(false);
const exporting = ref(false);
const datePattern = /^\d{4}-\d{2}-\d{2}$/;
const validRange = computed(() => datePattern.test(from.value) && datePattern.test(to.value) && from.value <= to.value);
const groupRows = computed(() => {
  const selected = section.value;
  return selected === "late_provider_events" ? [] : report.value?.[selected] ?? [];
});
const lateEvents = computed(() => report.value?.late_provider_events ?? []);
const utcDateFormat = computed(() => new Intl.DateTimeFormat(locale.value, {
  timeZone: "UTC", timeZoneName: "short", year: "numeric", month: "2-digit",
  day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit",
}));
const formattedSnapshot = computed(() => report.value
  ? utcDateFormat.value.format(new Date(report.value.snapshot_at)) : "");
const numberFormat = computed(() => new Intl.NumberFormat(locale.value));

function money(micros: string, currency: string): string {
  const amount = BigInt(micros);
  const magnitude = amount < 0n ? -amount : amount;
  const fraction = (magnitude % 1000000n).toString().padStart(6, "0").replace(/0+$/, "").padEnd(2, "0");
  return (amount < 0n ? "-" : "") + numberFormat.value.format(magnitude / 1000000n) + "." + fraction + " " + currency;
}

function rowKey(row: ReconciliationGroup): string {
  return JSON.stringify([row.source, row.provider, row.currency, row.code]);
}

function receiptRowKey(row: LateProviderEvent): string {
  return row.reference;
}

function entryLabel(row: ReconciliationGroup): string {
  const key = section.value === "orders" ? "pay.state." + row.code : "platform.reconciliation.type." + row.code;
  const label = t(key);
  return label === key ? row.code : label;
}

const columns = computed<DataTableColumns<ReconciliationGroup>>(() => {
  const result: DataTableColumns<ReconciliationGroup> = [
    {
      title: t("platform.reconciliation.source"), key: "source",
      render: (row) => t("platform.reconciliation.source." + row.source),
    },
  ];
  if (section.value !== "ledger") {
    result.push({ title: t("platform.reconciliation.provider"), key: "provider" });
  }
  result.push(
    { title: t("platform.reconciliation.entry"), key: "code", render: entryLabel },
    { title: t("platform.reconciliation.count"), key: "count", align: "right" },
  );
  if (section.value !== "ledger") {
    result.push({
      title: t("platform.reconciliation.wallet." + section.value), key: "wallet_micros", align: "right",
      render: (row) => row.wallet_micros == null ? "—" : money(row.wallet_micros, "USD"),
    });
  }
  result.push({
    title: t("platform.reconciliation.amount." + section.value), key: "amount_micros", align: "right", width: 175, fixed: "right",
    render: (row) => money(row.amount_micros, row.currency),
  });
  return result;
});

const lateColumns = computed<DataTableColumns<LateProviderEvent>>(() => [
  { title: t("platform.reconciliation.received_at"), key: "received_at", width: 190,
    render: (row) => utcDateFormat.value.format(new Date(row.received_at)) },
  { title: t("platform.reconciliation.provider"), key: "provider", width: 115 },
  { title: t("platform.reconciliation.entry"), key: "kind", width: 130,
    render: (row) => t(row.kind === "paid" ? "pay.state.paid" : "platform.reconciliation.type." + row.kind) },
  { title: t("platform.reconciliation.amount.late_provider_events"), key: "amount_micros", align: "right", width: 155,
    render: (row) => money(row.amount_micros, row.currency) },
  { title: t("platform.reconciliation.receipt_ref"), key: "reference", ellipsis: { tooltip: true } },
]);

async function load() {
  if (!validRange.value || loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    report.value = await getPlatformReconciliation(from.value, to.value);
  } catch (problem) {
    error.value = saveError(problem) || t("platform.reconciliation.error");
  } finally {
    loading.value = false;
  }
}

async function download() {
  if (!report.value || exporting.value) return;
  exporting.value = true;
  error.value = "";
  try {
    await downloadPlatformReconciliation(report.value.from, report.value.to);
  } catch {
    error.value = t("platform.reconciliation.export_error");
  } finally {
    exporting.value = false;
  }
}
</script>
