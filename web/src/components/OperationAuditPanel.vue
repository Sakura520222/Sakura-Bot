<template>
  <n-card size="small" :title="t('operation_audit.title')">
    <template #header-extra>
      <n-button size="small" :aria-expanded="expanded" @click="toggle">
        {{ t(expanded ? "flows.close" : "operation_audit.open") }}
      </n-button>
    </template>
    <n-space v-if="expanded" vertical :aria-busy="loading">
      <n-space justify="end">
        <n-button size="small" :disabled="loading" @click="load()">{{ t("flows.refresh") }}</n-button>
        <n-button v-if="next" size="small" :disabled="loading" @click="load(next)">
          {{ t("operation_audit.more") }}
        </n-button>
      </n-space>
      <n-alert v-if="failed" type="error">{{ t("operation_audit.error") }}</n-alert>
      <n-data-table v-if="items.length" :columns="columns" :data="items" :row-key="rowKey"
        :loading="loading" :scroll-x="780" :max-height="420" :bordered="false" size="small" />
      <n-skeleton v-else-if="loading" text :repeat="3" />
      <n-empty v-else-if="!failed" :description="t('operation_audit.empty')" />
    </n-space>
  </n-card>
</template>

<script setup lang="ts">
import { computed, h, onBeforeUnmount, ref } from "vue";
import { isAxiosError } from "axios";
import { NTag, type DataTableColumns } from "naive-ui";
import api from "@/api/client";
import { useI18n } from "@/i18n";

interface AuditEvent {
  id: string;
  action: string;
  actor: string;
  target?: string;
  success: boolean;
  created_at: string;
}

interface AuditPage {
  items: AuditEvent[];
  next?: string;
}

const props = defineProps<{ tenantId?: string }>();
const { t, locale } = useI18n();
const expanded = ref(false);
const loading = ref(false);
const failed = ref(false);
const items = ref<AuditEvent[]>([]);
const next = ref("");
let request: AbortController | undefined;

const rowKey = (row: AuditEvent) => row.id;
const dateFormat = computed(() => new Intl.DateTimeFormat(locale.value, { dateStyle: "medium", timeStyle: "medium" }));
const columns = computed<DataTableColumns<AuditEvent>>(() => [
  { title: t("operation_audit.time"), key: "created_at", width: 156,
    render: row => dateFormat.value.format(new Date(row.created_at)) },
  { title: t("operation_audit.action"), key: "action", minWidth: 156, ellipsis: { tooltip: true }, render: row => {
    const key = "operation_audit.action." + row.action;
    const label = t(key);
    return label === key ? row.action : label;
  } },
  { title: t("operation_audit.actor"), key: "actor", width: 190, ellipsis: { tooltip: true },
    render: row => row.actor === "anonymous" ? t("operation_audit.anonymous") : row.actor },
  { title: t("operation_audit.target"), key: "target", width: 190, ellipsis: { tooltip: true },
    render: row => row.target || "—" },
  { title: t("operation_audit.result"), key: "success", width: 88, render: row => h(NTag, {
    size: "small", type: row.success ? "success" : "error",
  }, () => t(row.success ? "operation_audit.success" : "operation_audit.failed")) },
]);

function toggle() {
  expanded.value = !expanded.value;
  if (expanded.value) {
    void load();
    return;
  }
  request?.abort();
  request = undefined;
  items.value = [];
  next.value = "";
  loading.value = false;
  failed.value = false;
}

async function load(before?: string) {
  if (!expanded.value || loading.value) return;
  const controller = new AbortController();
  request = controller;
  loading.value = true;
  failed.value = false;
  const tenantId = props.tenantId;
  try {
    const endpoint = tenantId ? "/v1/team/audit-events" : "/v1/admin/audit-events";
    const { data } = await api.get<{ data: AuditPage }>(endpoint, {
      params: { before },
      headers: tenantId ? { "X-Tenant-ID": tenantId } : undefined,
      signal: controller.signal,
    });
    if (request !== controller || controller.signal.aborted) return;
    items.value = before ? items.value.concat(data.data.items) : data.data.items;
    next.value = data.data.next ?? "";
  } catch (error) {
    if (request !== controller || controller.signal.aborted) return;
    if (isAxiosError(error) && [401, 403, 409].includes(error.response?.status ?? 0)) {
      items.value = [];
      next.value = "";
    }
    failed.value = true;
  } finally {
    if (request === controller) {
      request = undefined;
      loading.value = false;
    }
  }
}

onBeforeUnmount(() => request?.abort());
</script>
