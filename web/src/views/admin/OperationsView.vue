<template>
  <section>
    <div class="page-heading">
      <h2 class="page-title">{{ t("ops.title") }}</h2>
    </div>
    <n-alert v-if="error" type="error">{{ error }}</n-alert>
    <n-card v-if="session?.is_platform_owner" size="small" :title="t('ops.instance')">
      <template #header-extra
        ><n-button size="small" :loading="loading" @click="load">{{
          t("flows.refresh")
        }}</n-button></template
      >
      <n-descriptions v-if="data" bordered label-placement="top" :column="2">
        <n-descriptions-item :label="t('ops.version')">{{
          data.version
        }}</n-descriptions-item>
        <n-descriptions-item :label="t('ops.revision')">{{
          data.revision?.slice(0, 12) || "—"
        }}</n-descriptions-item>
        <n-descriptions-item :label="t('ops.schema')"
          >V{{ data.queues.schema_version }}</n-descriptions-item
        >
        <n-descriptions-item :label="t('ops.config')">{{
          data.queues.runtime_config_version || "—"
        }}</n-descriptions-item>
        <n-descriptions-item :label="t('ops.database')"
          >{{ data.db_in_use }} / {{ data.db_open }} ({{
            data.db_limit
          }})</n-descriptions-item
        >
        <n-descriptions-item :label="t('ops.deployment')">{{
          data.deploy_mode
        }}</n-descriptions-item>
      </n-descriptions>
    </n-card>
    <n-card v-if="data" class="mt-md" size="small" :title="t('ops.queues')">
      <n-grid cols="1 600:2" :x-gap="18" :y-gap="12">
        <n-gi v-for="stat in stats" :key="stat.key"
          ><n-statistic :label="t('ops.' + stat.key)" :value="stat.value"
        /></n-gi>
      </n-grid>
      <n-text depth="3">{{
        new Date(data.queues.sampled_at * 1000).toLocaleString()
      }}</n-text>
    </n-card>
    <ChannelMappingPanel v-if="session?.can_confirm_channel_mappings" />
    <OperationAuditPanel v-if="session?.authenticated && session.deploy_mode === 'saas' && session.is_platform_owner && session.user_id && session.csrf_token"
      :key="'audit-'+session.user_id+'-'+session.tenant_id" class="mt-md" />
  </section>
</template>
<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import api from "@/api/client";
import { useAuthSession } from "@/api/auth";
import OperationAuditPanel from "@/components/OperationAuditPanel.vue";
import ChannelMappingPanel from "./ChannelMappingPanel.vue";
const { session } = useAuthSession();
import { saveError } from "@/composables/autosave";
import { useI18n } from "@/i18n";
interface Snapshot {
  version: string;
  revision: string;
  deploy_mode: string;
  db_in_use: number;
  db_open: number;
  db_limit: number;
  queues: {
    sampled_at: number;
    schema_version: number;
    runtime_config_version: number;
    inference_reviews: number;
    webhook_backlog: number;
    workflow_backlog_partitions: number;
    tenant_erasure_jobs: number;
  };
}
const { t } = useI18n(),
  data = ref<Snapshot | null>(null),
  loading = ref(false),
  error = ref("");
const stats = computed(() =>
  (
    [
      "inference_reviews",
      "webhook_backlog",
      "workflow_backlog_partitions",
      "tenant_erasure_jobs",
    ] as const
  ).map((key) => ({ key, value: data.value?.queues[key] ?? 0 })),
);
async function load() {
  loading.value = true;
  error.value = "";
  try {
    const res = await api.get<{ data: Snapshot }>("/v1/admin/operations");
    data.value = res.data.data;
  } catch (e) {
    error.value = saveError(e) || t("ops.error");
  } finally {
    loading.value = false;
  }
}
onMounted(() => { if (session.value?.is_platform_owner) void load(); });
</script>
