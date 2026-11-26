<template>
  <div class="page">
    <header class="page-header">
      <h2 class="page-title">{{ t("webhook.title") }}</h2>
      <n-select v-model:value="account" style="max-width: 12rem" :disabled="loading || busy !== null" :options="[{label:'Main Bot',value:'main'},{label:'Assistant Bot',value:'assistant'}]" aria-label="Bot" @update:value="load"/>
      <n-button secondary :loading="loading" @click="load">{{ t("ai.completion.reload") }}</n-button>
    </header>
    <n-alert v-if="error" type="error" class="mt-md">{{ t(error) }}</n-alert>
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
import { computed, h, onMounted, ref } from "vue";
import { isAxiosError } from "axios";
import { NButton, type DataTableColumns } from "naive-ui";
import apiClient from "@/api/client";
import { useI18n } from "@/i18n";

interface Issue { update_id: number; status: string; attempts: number; retryable: boolean }
interface Queue { account_id: string; counts: Record<string, number>; issues: Issue[] }
const { t } = useI18n();
const account = ref("main");
const endpoint = computed(() => "/v1/admin/telegram/webhooks/"+account.value);
const state = ref<Queue | null>(null);
const loading = ref(true);
const disabled = ref(false);
const busy = ref<number | null>(null);
const error = ref("");
const statuses = computed(() => ["pending", "working", "sending", "done", "failed", "unknown", "limited", "ignored", "rejected", "invalid", "expired","original_pending","original_dispatching","original_delivered","original_uncertain","original_discarded"]
  .filter(key => ["pending", "failed", "unknown"].includes(key) || (state.value?.counts[key] ?? 0) > 0));
const columns = computed<DataTableColumns<Issue>>(() => [
  { title: "Update ID", key: "update_id" },
  { title: t("webhook.status"), key: "status", render: row => t("webhook.status." + row.status) },
  { title: t("webhook.retries"), key: "attempts" },
  { title: "", key: "action", render: row => row.retryable ? h(NButton, { secondary: true, size: "small", loading: busy.value === row.update_id,
    disabled: busy.value !== null, onClick: () => replay(row.update_id) }, () => t("webhook.retry")) : "" },
]);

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
onMounted(load);
</script>
