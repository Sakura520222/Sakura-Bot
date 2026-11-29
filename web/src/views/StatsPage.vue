<template>
  <StatsView v-if="!useTenantReport" />
  <n-tabs v-else-if="session?.legacy_admin_access" type="line" :key="session.tenant_id">
    <n-tab-pane name="community" :tab="t('tenant_analytics.title')" display-directive="if">
      <TenantAnalyticsView />
    </n-tab-pane>
    <n-tab-pane name="legacy" :tab="t('tenant_analytics.summary_history')" display-directive="if">
      <StatsView />
    </n-tab-pane>
  </n-tabs>
  <TenantAnalyticsView v-else :key="session?.tenant_id" />
</template>

<script setup lang="ts">
import { computed, defineAsyncComponent } from "vue";
import { useI18n } from "@/i18n";
import { useAuthSession } from "@/api/auth";

const { t } = useI18n();
const { session } = useAuthSession();
const useTenantReport = computed(() =>
  session.value?.deploy_mode === "saas" || session.value?.legacy_admin_access === false,
);
const StatsView = defineAsyncComponent(() => import("./StatsView.vue"));
const TenantAnalyticsView = defineAsyncComponent(() => import("./TenantAnalyticsView.vue"));
</script>
