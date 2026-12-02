<template>
  <div class="page">
    <header class="page-header">
      <h2 class="page-title">{{ t("webhook.title") }}</h2>
      <n-select v-model:value="account" style="max-width: 12rem" :disabled="loading || busy !== null" :options="[{label:'Main Bot',value:'main'},{label:'Assistant Bot',value:'assistant'}]" aria-label="Bot" @update:value="load"/>
      <n-button secondary :loading="loading" @click="load">{{ t("ai.completion.reload") }}</n-button>
    </header>
    <n-alert v-if="error" type="error" class="mt-md">{{ t(error) }}</n-alert>
    <n-card
      v-if="account === 'main' && (transport?.supported || transportLoading || transportError)"
      :title="t('webhook.transport.title')"
      size="small"
      class="mt-md"
    >
      <template #header-extra>
        <n-button size="small" secondary :loading="transportLoading" @click="loadTransport">{{ t("ai.completion.reload") }}</n-button>
      </template>
      <n-skeleton v-if="transportLoading && !transport" text :repeat="2" />
      <n-alert v-else-if="transportError" type="warning">{{ t("webhook.transport.load_error") }}</n-alert>
      <template v-else-if="transport?.supported">
        <n-grid cols="1 600:2" :x-gap="18" :y-gap="12">
          <n-gi>
            <n-statistic :label="t('webhook.transport.mode')" :value="t('webhook.transport.mode.' + transport.mode)" />
          </n-gi>
          <n-gi>
            <n-statistic :label="t('webhook.transport.continuity')" :value="observedDuration(transport.continuous_seconds)" />
          </n-gi>
          <n-gi>
            <n-statistic
              :label="t('webhook.transport.heartbeat')"
              :value="transport.heartbeat_lag_ms == null ? '—' : formatUnit(transport.heartbeat_lag_ms, 'millisecond')"
            />
          </n-gi>
          <n-gi>
            <n-statistic
              :label="t('webhook.transport.pending')"
              :value="transport.pending_updates == null ? '—' : countFormat.format(transport.pending_updates)"
            />
          </n-gi>
          <n-gi>
            <n-statistic :label="t('webhook.transport.registration')" :value="transportRegistration" />
          </n-gi>
        </n-grid>
        <n-alert :type="transport.ready ? 'success' : transport.mode === 'webhook' ? 'info' : 'warning'" class="mt-md">
          {{ t("webhook.transport.reason." + transport.reason) }}
        </n-alert>
        <n-text v-if="transportCheckedAt" depth="3">
          {{ t("webhook.transport.last_checked", { time: transportCheckedAt.toLocaleString(locale, { dateStyle: "short", timeStyle: "medium" }) }) }}
        </n-text>
      </template>
    </n-card>
    <n-skeleton v-if="loading && !state" text :repeat="3" />
    <n-empty v-else-if="disabled" :description="t('webhook.off')" class="mt-md" />
    <template v-if="state">
      <n-card :title="t('webhook.counts')" class="mt-md">
        <n-space size="large">
          <n-statistic v-for="status in statuses" :key="status" :label="t('webhook.status.' + status)" :value="state.counts[status] ?? 0" />
        </n-space>
      </n-card>
      <n-card :title="t('webhook.issues')" class="mt-md">
        <n-empty v-if="!state.issues.length" :description="t('webhook.empty')" />
        <template v-else>
          <n-text v-if="state.issues.some(row => row.status === 'unknown')" depth="3">{{ t("webhook.unknown_hint") }}</n-text>
          <n-data-table :columns="columns" :data="state.issues" :row-key="(row: Issue) => row.update_id" :scroll-x="480" :bordered="false" size="small" />
        </template>
      </n-card>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, h, onMounted, onUnmounted, ref } from "vue";
import { isAxiosError } from "axios";
import { NButton, type DataTableColumns } from "naive-ui";
import apiClient from "@/api/client";
import { useI18n } from "@/i18n";

interface Issue { update_id: number; status: string; attempts: number; retryable: boolean }
interface Queue { account_id: string; counts: Record<string, number>; issues: Issue[] }
interface MainTransport {
  supported: boolean;
  mode: "mtproto" | "webhook" | "unknown";
  continuous_seconds: number;
  heartbeat_lag_ms?: number;
  pending_updates?: number;
  webhook_registered?: boolean;
  ready: boolean;
  reason: "ready" | "native_inactive" | "heartbeat_stale" | "telegram_unavailable" | "webhook_registered" | "backlog_requires_observation";
}
const { t, locale } = useI18n();
const account = ref("main");
const endpoint = computed(() => "/v1/admin/telegram/webhooks/"+account.value);
const state = ref<Queue | null>(null);
const loading = ref(true);
const disabled = ref(false);
const busy = ref<number | null>(null);
const error = ref("");
const transport = ref<MainTransport | null>(null);
const transportLoading = ref(false);
const transportError = ref(false);
const transportCheckedAt = ref<Date | null>(null);
const transportRequest = new AbortController();
const countFormat = computed(() => new Intl.NumberFormat(locale.value));
const transportRegistration = computed(() => {
  const registered = transport.value?.webhook_registered;
  if (registered == null) return "—";
  return t(registered ? "webhook.transport.registered" : "webhook.transport.unregistered");
});
const statuses = computed(() => ["pending", "working", "sending", "done", "failed", "unknown", "limited", "ignored", "rejected", "invalid", "expired","original_pending","original_dispatching","original_delivered","original_uncertain","original_discarded"]
  .filter(key => ["pending", "failed", "unknown"].includes(key) || (state.value?.counts[key] ?? 0) > 0));
const columns = computed<DataTableColumns<Issue>>(() => [
  { title: "Update ID", key: "update_id" },
  { title: t("webhook.status"), key: "status", render: row => t("webhook.status." + row.status) },
  { title: t("webhook.retries"), key: "attempts" },
  { title: "", key: "action", render: row => row.retryable ? h(NButton, { secondary: true, size: "small", loading: busy.value === row.update_id,
    disabled: busy.value !== null, onClick: () => replay(row.update_id) }, () => t("webhook.retry")) : "" },
]);

function formatUnit(value: number, unit: "hour" | "minute" | "second" | "millisecond") {
  return new Intl.NumberFormat(locale.value, { style: "unit", unit, unitDisplay: "short" }).format(value);
}
function observedDuration(seconds: number) {
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor(seconds / 60) % 60;
  if (hours > 0) return formatUnit(hours, "hour") + " " + formatUnit(minutes, "minute");
  return formatUnit(seconds, "second");
}

async function loadTransport() {
  if (transportLoading.value) return;
  transportLoading.value = true;
  transportError.value = false;
  try {
    const result = await apiClient.get<{ data: MainTransport }>("/v1/admin/telegram/main-transport", {
      signal: transportRequest.signal,
    });
    if (!transportRequest.signal.aborted) {
      transport.value = result.data.data;
      transportCheckedAt.value = new Date();
    }
  } catch (cause) {
    if (transportRequest.signal.aborted) return;
    transport.value = null;
    transportError.value = !isAxiosError(cause) || cause.response?.status !== 404;
  } finally {
    if (!transportRequest.signal.aborted) transportLoading.value = false;
  }
}

async function load() {
  loading.value = true; error.value = ""; disabled.value = false;
  try { state.value = (await apiClient.get<{ data: Queue }>(endpoint.value)).data.data; }
  catch (e) {
    state.value = null;
    if (isAxiosError(e) && e.response?.data?.code === "WEBHOOK_QUEUE_UNAVAILABLE") disabled.value = true;
    else error.value = "webhook.load_error";
  } finally { loading.value = false; }
}
async function replay(id: number) {
  if (busy.value !== null) return;
  busy.value = id;
  try { await apiClient.post(endpoint.value + "/" + id + "/retry"); await load(); }
  catch { await load(); error.value = "webhook.retry_error"; }
  finally { busy.value = null; }
}
onMounted(() => {
  void load();
  void loadTransport();
});
onUnmounted(() => transportRequest.abort());
</script>
