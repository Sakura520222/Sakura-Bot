<template>
  <section class="wiki-channel-message-results" :aria-label="t('wikiMessageSearch.results')" :aria-busy="loading" aria-live="polite">
    <WikiSkeleton v-if="loading" variant="rows" />
    <WikiState v-else-if="!query.trim()" :title="t('wikiMessageSearch.start')" />
    <WikiState v-else-if="queryTooLong" variant="error" :title="t('wikiMessageSearch.tooLong')" />
    <WikiState v-else-if="error" variant="error" :title="t(error)">
      <button type="button" @click="revision++">{{ t('wikiMessageSearch.retry') }}</button>
    </WikiState>
    <template v-else-if="result">
      <p v-if="result.partial" class="wiki-meta wiki-message-feedback" role="status">
        {{ t('wikiMessageSearch.partial') }}
        <button type="button" @click="revision++">{{ t('wikiMessageSearch.retry') }}</button>
      </p>
      <WikiState v-if="!result.items.length && !result.partial" :title="t('wikiMessageSearch.empty')" />
      <ol v-else-if="result.items.length" class="wiki-message-results">
        <li v-for="item in result.items" :key="item.url" class="wiki-card">
          <h3 class="wiki-message-result-heading">
            <a :href="item.url" target="_blank" rel="noopener noreferrer">
              {{ item.title || item.url.split('/')[3] }}
            </a>
            <time v-if="item.timestamp" class="wiki-meta" :datetime="item.timestamp.toISOString()">
              {{ dateFormat.format(item.timestamp) }}
            </time>
          </h3>
          <p>{{ item.excerpt }}</p>
        </li>
      </ol>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onActivated, onBeforeUnmount, onDeactivated, onMounted, ref, watch } from "vue";
import { publicChannelSearchQueryLimit, searchPublicChannelMessages, type PublicChannelMessageSearch } from "../../api/wiki";
import { useI18n } from "../../i18n";
import WikiSkeleton from "./WikiSkeleton.vue";
import WikiState from "./WikiState.vue";

const props = defineProps<{ query: string }>();
const { t, locale } = useI18n();
const active = ref(true);
const visible = ref(!document.hidden);
const revision = ref(0);
const loading = ref(false);
const error = ref("");
const result = ref<{
  items: (PublicChannelMessageSearch["items"][number] & { timestamp?: Date })[];
  partial: boolean;
}>();
const queryTooLong = computed(() => Array.from(props.query.trim()).length > publicChannelSearchQueryLimit);
const dateFormat = computed(() => new Intl.DateTimeFormat(locale.value, { dateStyle: "medium", timeStyle: "short" }));
const telegramPost = /^https:\/\/t\.me\/[a-zA-Z][a-zA-Z0-9_]{0,31}\/[1-9][0-9]{0,18}$/;

watch([() => props.query.trim(), active, visible, revision], async ([query, selected, foreground], _, cleanup) => {
  result.value = undefined;
  error.value = "";
  loading.value = Boolean(query && selected && foreground && !queryTooLong.value);
  if (!loading.value) return;
  const request = new AbortController();
  cleanup(() => request.abort());
  try {
    const data = await searchPublicChannelMessages(query, request.signal);
    if (request.signal.aborted) return;
    result.value = {
      partial: data.partial,
      items: data.items.filter((item) => typeof item?.title === "string" && typeof item.excerpt === "string"
        && typeof item.url === "string" && telegramPost.test(item.url))
        .map((item) => {
          const timestamp = new Date(item.published_at * 1000);
          return { ...item, timestamp: item.published_at > 0 && Number.isFinite(timestamp.getTime()) ? timestamp : undefined };
        }),
    };
  } catch (cause) {
    if (!request.signal.aborted) {
      error.value = (cause as { status?: number })?.status === 429 ? "wikiMessageSearch.busy" : "wikiMessageSearch.unavailable";
    }
  } finally {
    if (!request.signal.aborted) loading.value = false;
  }
}, { immediate: true, flush: "sync" });

function syncVisibility() { visible.value = !document.hidden; }
function hideResults() { visible.value = false; }
onActivated(() => { active.value = true; });
onDeactivated(() => { active.value = false; });
onMounted(() => {
  document.addEventListener("visibilitychange", syncVisibility);
  window.addEventListener("pagehide", hideResults);
  window.addEventListener("pageshow", syncVisibility);
});
onBeforeUnmount(() => {
  document.removeEventListener("visibilitychange", syncVisibility);
  window.removeEventListener("pagehide", hideResults);
  window.removeEventListener("pageshow", syncVisibility);
});
</script>

<style scoped>
.wiki-channel-message-results {
  margin-block-start: 14px;
}
.wiki-message-feedback {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 8px;
  margin: 0 0 8px;
}
.wiki-message-results {
  list-style: none;
  margin: 0;
  padding: 0;
  display: grid;
  gap: 8px;
}
.wiki-message-result-heading {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  justify-content: space-between;
  gap: 4px 12px;
}
.wiki-message-result-heading a {
  overflow-wrap: anywhere;
}
.wiki-message-result-heading time {
  font-weight: 400;
}
.wiki-message-results p {
  white-space: pre-line;
  overflow-wrap: anywhere;
}
</style>
