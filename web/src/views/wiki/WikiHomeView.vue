<template>
  <div class="wiki-view">
    <header class="wiki-page-heading" :class="{ 'wiki-home-feed-heading': tab !== 'channels' }">
      <h1>{{ tab === "channels" ? "频道目录" : tab === "contributions" ? "频道供稿" : "资讯" }}</h1>
      <div v-if="tab !== 'channels'" class="wiki-home-actions">
        <button v-if="tab === 'recommended'" @click="refresh = Date.now()">换一批</button>
        <button v-else-if="tab === 'contributions'" :disabled="contributionLoading" @click="contributionRefresh++">刷新</button>
        <RouterLink :to="{ name: 'WikiGlobalSearch', query: { source: 'messages' } }">
          {{ t('wikiMessageSearch.label') }}
        </RouterLink>
      </div>
    </header>
    <nav v-if="tab !== 'channels'" class="wiki-feed-tabs" aria-label="首页栏目">
      <RouterLink v-for="entry in tabs" :key="entry.id" :to="{ name: 'WikiHome', query: { tab: entry.id === 'recommended' ? undefined : entry.id } }"
        :aria-current="tab === entry.id ? 'page' : undefined">{{ entry.label }}</RouterLink>
    </nav>
    <WikiFeed v-if="tab === 'recommended' || tab === 'latest'" :url="feedUrl" :item-key="(item: WikiCard) => item.id" label="公开资讯" empty-title="暂无公开资讯">
      <template #default="{ item }"><WikiFeedCard :item="item" /></template>
    </WikiFeed>
    <template v-else-if="tab === 'contributions'">
      <WikiSkeleton v-if="contributionLoading" variant="rows" />
      <div v-else-if="contributionError" class="wiki-error" role="alert">暂时无法核对频道供稿 <button @click="contributionRefresh++">重试</button></div>
      <template v-else-if="contributions">
        <p v-if="contributions.partial" class="wiki-meta" role="status">部分频道暂时无法核对，可以稍后刷新。</p>
        <WikiState v-if="!contributions.items.length && !contributions.partial" variant="empty" title="暂无公开供稿" />
        <RouterLink v-for="item in contributions.items" :key="item.url" :to="item.url" class="wiki-directory-row">
          <span><strong>{{ item.title }}</strong><small>{{ item.space_name }}</small></span>
        </RouterLink>
      </template>
    </template>
    <template v-else>
      <WikiSkeleton v-if="loading" variant="rows" />
      <div v-else-if="error" class="wiki-error" role="alert">{{ error }} <button @click="reload()">重试</button></div>
      <WikiState v-else-if="!channels?.length" variant="empty" title="暂无公开频道" />
      <template v-else>
        <label class="wiki-directory-filter">筛选频道<input v-model="filter" type="search" maxlength="100" /></label>
        <WikiState v-if="!filtered.length" variant="empty" title="没有匹配的频道" />
        <RouterLink v-for="channel in filtered" :key="channel.id" :to="`/wiki/${channel.id}`" class="wiki-directory-row">
          <WikiAvatar :channel-id="channel.id" :title="channel.title" :size="48" />
          <span><strong>{{ getChannelName(channel.id, channel.username, channel.title) }}</strong></span>
          <span class="wiki-meta">{{ channel.page_count }} 篇</span>
        </RouterLink>
      </template>
    </template>
  </div>
</template>

<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import { computed, onActivated, onDeactivated, ref, watch } from "vue";
import type { RouteLocationNormalized } from "vue-router";
import { publicWikiUrl, type WikiCard, type WikiChannel } from "../../api/wiki";
import { useWikiResource, wikiUrl } from "../../composables/wiki-store";
import { useI18n } from "../../i18n";
import WikiAvatar from "./WikiAvatar.vue";
import WikiFeed from "./WikiFeed.vue";
import WikiFeedCard from "./WikiFeedCard.vue";
import WikiSkeleton from "./WikiSkeleton.vue";
import WikiState from "./WikiState.vue";

defineOptions({ name: "WikiHomeView" });
const { viewRoute: route } = defineProps<{ viewRoute: RouteLocationNormalized }>();
const { t } = useI18n();
const filter = ref("");
const refresh = ref(0);
const tabs = [
  { id: "recommended", label: "推荐" },
  { id: "latest", label: "最新" },
  { id: "contributions", label: "频道供稿" },
];
const tab = computed(() => {
  const value = route.query.tab;
  return value === "latest" || value === "channels" || value === "contributions" ? value : "recommended";
});
const feedUrl = computed(() => wikiUrl("/news", { mode: tab.value, refresh: tab.value === "recommended" ? refresh.value || undefined : undefined }));
const active = ref(true);
onActivated(() => { active.value = true; });
onDeactivated(() => { active.value = false; });
interface ContributionList {
  items: { url: string; title: string; space_name: string }[];
  partial: boolean;
}
const contributions = ref<ContributionList>();
const contributionLoading = ref(false);
const contributionError = ref(false);
const contributionRefresh = ref(0);
watch([tab, contributionRefresh, active], async ([section, , visible], _, onCleanup) => {
  contributions.value = undefined;
  contributionError.value = false;
  contributionLoading.value = section === "contributions" && visible;
  if (!contributionLoading.value) return;
  const controller = new AbortController();
  onCleanup(() => controller.abort());
  try {
    const result = await publicWikiUrl<ContributionList>(wikiUrl("/news/contributions"), controller.signal);
    if (!controller.signal.aborted) contributions.value = result;
  } catch {
    if (!controller.signal.aborted) contributionError.value = true;
  } finally {
    if (!controller.signal.aborted) contributionLoading.value = false;
  }
}, { immediate: true });
const { data: channels, loading, error, reload } = useWikiResource<WikiChannel[]>(
  () => tab.value === "channels" ? wikiUrl("/channels") : null, publicWikiUrl, { ttlMs: 30_000 },
);
const filtered = computed(() => {
  const needle = filter.value.trim().toLowerCase();
  return (channels.value ?? []).filter((channel) => `${channel.title} ${channel.username}`.toLowerCase().includes(needle));
});
</script>
