<template>
  <div class="analytics-page">
    <header class="page-head">
      <div>
        <h2 class="page-title">{{ tt("title") }}</h2>
        <p class="page-subtitle">{{ tt("description") }}</p>
      </div>
      <n-button secondary :loading="loading" @click="load">{{ tt("refresh") }}</n-button>
    </header>

    <n-card class="panel-card">
      <div class="report-filters">
        <label class="report-filter">
          <span>{{ tt("community") }}</span>
          <n-select v-model:value="community" :aria-label="tt('community')"
            :options="communityOptions" :disabled="communities.length === 0" filterable />
        </label>
        <label class="report-filter">
          <span>{{ tt("period") }}</span>
          <n-select v-model:value="days" :aria-label="tt('period')" :options="periods" />
        </label>
      </div>
      <n-alert v-if="failed" type="error" :title="tt('error')">
        <n-button size="small" secondary @click="load">{{ tt("retry") }}</n-button>
      </n-alert>
      <div v-else-if="loading" class="report-totals" aria-busy="true">
        <n-skeleton v-for="metric in metricKeys" :key="metric" height="76px" />
      </div>
      <n-empty v-else-if="report && !communities.length" :description="tt('no_communities')">
        <template #extra>
          <n-button quaternary @click="router.push('/communities')">{{ tt("open_communities") }}</n-button>
        </template>
      </n-empty>
      <dl v-else-if="report" class="report-totals">
        <div v-for="metric in metricKeys" :key="metric" class="report-total">
          <dt>{{ tt(metric) }}</dt>
          <dd>{{ number.format(report.total[metric]) }}</dd>
          <dd class="metric-description">{{ tt(metric + "_note") }}</dd>
        </div>
      </dl>
    </n-card>

    <template v-if="report && !loading && communities.length">
      <n-card :title="tt('daily')" class="panel-card">
        <div class="report-table-tools">
          <span>{{ report.from }} – {{ report.through }} (UTC)</span>
          <n-button secondary size="small" @click="download">{{ tt("download") }}</n-button>
        </div>
        <n-data-table size="small" :columns="dailyColumns" :data="recentDays" :scroll-x="560"
          :pagination="{ pageSize: 14 }" :row-key="dayKey" />
      </n-card>
      <n-card v-if="report.by_community.length > 1" :title="tt('comparison')" class="panel-card">
        <n-data-table size="small" :columns="communityColumns" :data="communityRows"
          :scroll-x="560" :pagination="{ pageSize: 14 }" :row-key="communityKey" />
      </n-card>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, onScopeDispose, ref, watch } from "vue";
import { useI18n } from "@/i18n";
import { useRouter } from "vue-router";
import type { DataTableColumns } from "naive-ui";
import { getActivityReport, type ActivityCounts, type ActivityReport } from "@/api/analytics";

const { t, locale } = useI18n();
const router = useRouter();
const tt = (key: string) => t("tenant_analytics." + key);
const metricKeys = ["archived_messages", "summaries", "delivered", "intercepted"] as const;
const community = ref("");
const days = ref(30);
const report = ref<ActivityReport>();
const communities = ref<ActivityReport["communities"]>([]);
const loading = ref(true);
const failed = ref(false);
const number = computed(() => new Intl.NumberFormat(locale.value));
const communityOptions = computed(() => [
  { label: tt("all_communities"), value: "" },
  ...communities.value.map(item => ({ value: item.id, label: item.name })),
]);
const periods = computed(() =>
  [7, 30, 90].map(value => ({ value, label: t("tenant_analytics.days", { count: value }) })),
);

type DayRow = ActivityReport["daily"][number];
type CommunityRow = ActivityReport["by_community"][number] & { name: string };
const dayKey = (row: DayRow) => row.date;
const communityKey = (row: CommunityRow) => row.community_id;
function metricColumns<T extends ActivityCounts>(): DataTableColumns<T> {
  return metricKeys.map(key => ({
    title: tt(key), key, align: "right", render: (row: T) => number.value.format(row[key]),
  }));
}
const dailyColumns = computed<DataTableColumns<DayRow>>(() => [
  { title: tt("date"), key: "date", width: 124 }, ...metricColumns<DayRow>(),
]);
const recentDays = computed(() => [...(report.value?.daily ?? [])].reverse());
const communityColumns = computed<DataTableColumns<CommunityRow>>(() => [
  { title: tt("community"), key: "name", minWidth: 140 }, ...metricColumns<CommunityRow>(),
]);
const communityRows = computed(() => {
  const names = new Map(communities.value.map(item => [item.id, item.name]));
  return (report.value?.by_community ?? []).map(row => ({
    ...row, name: names.get(row.community_id) ?? tt("community"),
  }));
});

let request: AbortController | undefined;
async function load() {
  request?.abort();
  const current = new AbortController();
  request = current;
  loading.value = true;
  failed.value = false;
  report.value = undefined;
  try {
    const data = await getActivityReport(community.value, days.value, current.signal);
    if (!current.signal.aborted) {
      report.value = data;
      communities.value = data.communities;
    }
  } catch {
    if (!current.signal.aborted) failed.value = true;
  } finally {
    if (!current.signal.aborted) loading.value = false;
  }
}
watch([community, days], load, { immediate: true });
onScopeDispose(() => request?.abort());

function download() {
  const current = report.value;
  if (!current) return;
  const header = [tt("date"), ...metricKeys.map(tt)].map(value => '"' + value.replace(/"/g, '""') + '"');
  const lines = [header.join(","),
    ...current.daily.map(row => [row.date, ...metricKeys.map(key => row[key])].join(",")),
  ];
  const url = URL.createObjectURL(new Blob(["\uFEFF", lines.join("\r\n")], { type: "text/csv;charset=utf-8" }));
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = `sakura-analytics-${current.from}-${current.through}.csv`;
  anchor.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}
</script>

<style scoped>
.analytics-page {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  min-width: 0;
  gap: var(--spacing-lg, 16px);
}
.page-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
}
.panel-card {
  min-width: 0;
}
.report-filters, .report-table-tools {
  display: flex;
  align-items: end;
  flex-wrap: wrap;
  gap: 12px;
  margin-bottom: 16px;
}
.report-filter {
  display: grid;
  gap: 6px;
  width: min(100%, 15rem);
}
.report-table-tools {
  justify-content: space-between;
  align-items: center;
}
.report-totals {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 12rem), 1fr));
  gap: 16px;
  margin: 0;
}
.report-total {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 12px 0;
  border-top: 1px solid var(--md-sys-color-outline-variant);
}
.report-total dd {
  margin: 0;
}
.report-total dd:not(.metric-description) {
  font-size: 1.75rem;
  font-weight: 650;
  font-variant-numeric: tabular-nums;
}
.metric-description {
  color: var(--md-sys-color-on-surface-variant);
  font-size: 0.8125rem;
}
@media (max-width: 550px) {
  .report-filter {
    width: 100%;
  }
}
</style>
