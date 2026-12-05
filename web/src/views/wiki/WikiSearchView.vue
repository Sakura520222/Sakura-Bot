<template>
  <div class="wiki-view">
    <header class="wiki-page-heading"><h1>{{ channel ? "频道搜索" : "探索" }}</h1></header>
    <nav v-if="!channel" class="wiki-feed-tabs" :aria-label="t('wikiMessageSearch.scope')">
      <RouterLink :to="articleRoute" :aria-current="!messageSearch ? 'page' : undefined">
        {{ t('wikiMessageSearch.articles') }}
      </RouterLink>
      <RouterLink :to="messageRoute" :aria-current="messageSearch ? 'page' : undefined">
        {{ t('wikiMessageSearch.messages') }}
      </RouterLink>
    </nav>
    <form class="wiki-search-controls" @submit.prevent="submit()">
      <label for="wiki-search-input">{{ messageSearch ? t('wikiMessageSearch.label') : '搜索公开知识' }}</label>
      <div class="wiki-searchbar">
        <input id="wiki-search-input" v-model="draft.q" type="search" :maxlength="messageSearch ? publicChannelSearchQueryLimit : 200"
          :placeholder="messageSearch ? t('wikiMessageSearch.placeholder') : '输入关键词、主题或实体'"
          :list="messageSearch ? undefined : 'wiki-search-suggestions'" />
        <datalist v-if="!messageSearch" id="wiki-search-suggestions">
          <option v-for="suggestion in suggestions" :key="suggestion" :value="suggestion" />
        </datalist>
        <button class="wiki-primary" :disabled="messageSearch && !draft.q.trim() && !filters.q">
          {{ messageSearch ? t('wikiMessageSearch.submit') : '搜索' }}
        </button>
      </div>
      <div v-if="!messageSearch" class="wiki-filters">
        <label>类型
          <select v-model="draft.kind" @change="submit()">
            <option value="">全部类型</option>
            <option v-for="(label, key) in kindLabels" :key="key" :value="key">{{ label }}</option>
          </select>
        </label>
        <label>主题 <input v-model="draft.topic" maxlength="160" @change="submit()" /></label>
        <label>发布起始 <input v-model="draft.after" type="date" @change="submit()" /></label>
      </div>
    </form>
    <div v-if="!messageSearch && chips.length" class="wiki-filters" aria-label="已应用的筛选">
      <button v-for="chip in chips" :key="chip.key" :aria-label="`移除${chip.label}`" @click="remove(chip.key)">
        {{ chip.label }} ×
      </button>
    </div>
    <WikiChannelMessageResults v-if="messageSearch" :key="messageRefresh" :query="filters.q" />
    <WikiFeed v-else :url="url" :channel="channel" :item-key="(item: WikiCard) => item.id" label="搜索结果" empty-title="没有匹配的知识条目">
      <template #default="{ item, terms }"><WikiFeedCard :item="item" :terms="terms" /></template>
    </WikiFeed>
  </div>
</template>

<script setup lang="ts">
import { computed, reactive, ref, watch } from "vue";
import { useRouter, type RouteLocationNormalized } from "vue-router";
import { kindLabels, publicChannelSearchQueryLimit, type WikiCard } from "../../api/wiki";
import { wikiUrl } from "../../composables/wiki-store";
import { useI18n } from "../../i18n";
import WikiChannelMessageResults from "./WikiChannelMessageResults.vue";
import WikiFeed from "./WikiFeed.vue";
import WikiFeedCard from "./WikiFeedCard.vue";

defineOptions({ name: "WikiSearchView" });
const { viewRoute: route } = defineProps<{ viewRoute: RouteLocationNormalized }>();
const router = useRouter();
const { t } = useI18n();
const channel = computed(() => String(route.params.channel || ""));
const messageSearch = computed(() => !channel.value && route.query.source === "messages");
const messageRefresh = ref(0);
const keys = ["q", "kind", "topic", "after"] as const;
type Filter = (typeof keys)[number];
const filters = computed(() => ({
  q: String(route.query.q || ""), kind: String(route.query.kind || ""),
  topic: String(route.query.topic || ""), after: String(route.query.after || ""),
}));
const articleRoute = computed(() => ({
  name: "WikiGlobalSearch",
  query: {
    q: filters.value.q || undefined,
    kind: !messageSearch.value ? filters.value.kind || undefined : undefined,
    topic: !messageSearch.value ? filters.value.topic || undefined : undefined,
    after: !messageSearch.value ? filters.value.after || undefined : undefined,
  },
}));
const messageRoute = computed(() => ({ name: "WikiGlobalSearch", query: { source: "messages", q: filters.value.q || undefined } }));
const draft = reactive({ ...filters.value });
const suggestions = ref(readSuggestions());
function readSuggestions(): string[] {
  try {
    const value: unknown = JSON.parse(sessionStorage.getItem("sakura-wiki-searches") || "[]");
    if (Array.isArray(value)) return value.filter((item) => typeof item === "string").slice(0, 8);
  } catch { /* Search suggestions are optional. */ }
  return [];
}
watch(filters, (value) => Object.assign(draft, value));
const url = computed(() => wikiUrl("/feed", { mode: "search", channel: channel.value, ...filters.value }));
const chips = computed(() => keys.filter((key) => filters.value[key]).map((key) => ({
  key, label: key === "kind" ? kindLabels[filters.value.kind] ?? filters.value.kind : filters.value[key],
})));
function submit() {
  const q = draft.q.trim();
  if (messageSearch.value) {
    if (q === filters.value.q) {
      messageRefresh.value++;
      return;
    }
    void router.push({ name: "WikiGlobalSearch", query: { source: "messages", q: q || undefined } });
    return;
  }
  if (q) {
    suggestions.value = [q, ...readSuggestions().filter((value) => value !== q)].slice(0, 8);
    try { sessionStorage.setItem("sakura-wiki-searches", JSON.stringify(suggestions.value)); } catch { /* optional */ }
  }
  void router.push({ path: route.path, query: {
    q: q || undefined, kind: draft.kind || undefined, topic: draft.topic.trim() || undefined,
    after: draft.after || undefined,
  } });
}
function remove(key: Filter) {
  draft[key] = "";
  submit();
}
</script>
