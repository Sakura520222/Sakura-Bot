<template>
  <main class="space-reader">
    <header class="reader-header">
      <router-link v-if="!privateBase" :to="home">{{
        index?.name || t("spaces.title")
      }}</router-link
      ><n-text v-else strong>{{ index?.name || t("spaces.title") }}</n-text
      ><WikiDomainLogin
        v-if="!privateBase"
        :slug="String(route.params.spaceSlug || '')"
      />
    </header>
    <n-alert v-if="error" type="warning">{{ error }}</n-alert>
    <n-spin v-else :show="busy">
      <template v-if="index">
        <template v-if="article">
          <n-button v-if="privateBase" text @click="localPage = ''"
            >← {{ index.name }}</n-button
          >
          <h1>{{ article.title }}</h1>
          <WikiMarkdown :text="article.markdown" />
          <section v-if="article.citations.length">
            <h2>{{ t("spaces.citations") }}</h2>
            <ol>
              <li v-for="c in article.citations" :id="c.anchor" :key="c.anchor">
                <a :href="'#' + c.anchor">{{ c.label }}</a>
                {{ c.excerpt || t("spaces.verified") }}
              </li>
            </ol>
          </section>
          <section v-if="article.links.length">
            <h2>{{ t("spaces.links") }}</h2>
            <n-space>
              <n-button
                v-for="slug in article.links"
                :key="slug"
                text
                type="primary"
                @click="openPage(slug)"
                >{{ pageTitle(slug) }}</n-button
              >
            </n-space>
          </section>
        </template>
        <template v-else>
          <h1>{{ index.name }}</h1>
          <n-form inline @submit.prevent="find"
            ><n-form-item :label="t('spaces.search')"
              ><n-input v-model:value="query" clearable :maxlength="128"
            /></n-form-item>
            <n-form-item
              ><n-button attr-type="submit">{{
                t("spaces.search")
              }}</n-button></n-form-item
            ></n-form
          >
          <n-empty v-if="!matches.length" :description="t('spaces.empty')" />
          <n-list v-else
            ><n-list-item v-for="p in matches" :key="p.slug">
              <router-link v-if="!privateBase" :to="pageURL(p.slug)">{{
                p.title
              }}</router-link>
              <n-button v-else text type="primary" @click="openPage(p.slug)">{{
                p.title
              }}</n-button>
            </n-list-item></n-list
          >
          <section v-if="graph.edges.length">
            <h2>{{ t("spaces.graph") }}</h2>
            <ul>
              <li v-for="edge in graph.edges" :key="edge.from + '/' + edge.to">
                <n-button text @click="openPage(edge.from)">{{
                  pageTitle(edge.from)
                }}</n-button>
                →
                <n-button text @click="openPage(edge.to)">{{
                  pageTitle(edge.to)
                }}</n-button>
              </li>
            </ul>
          </section>
        </template>
      </template>
    </n-spin>
  </main>
</template>
<script setup lang="ts">
import {
  computed,
  nextTick,
  onBeforeUnmount,
  onMounted,
  ref,
  watch,
} from "vue";
import { useRoute, useRouter } from "vue-router";
import {
  readSpace,
  type ReaderIndex,
  type PageLink,
  type Article,
  type Graph,
} from "@/api/wiki-spaces";
import { useI18n } from "@/i18n";
import WikiDomainLogin from "./WikiDomainLogin.vue";
import WikiMarkdown from "./WikiMarkdown.vue";
const props = defineProps<{ privateBase?: string }>();
const route = useRoute(),
  router = useRouter(),
  { t } = useI18n();
const home = computed(
  () => "/w/" + encodeURIComponent(String(route.params.spaceSlug || "")),
);
const base = computed(() => props.privateBase || "/public" + home.value);
const pageURL = (slug: string) =>
  home.value + "/pages/" + encodeURIComponent(slug);
const query = ref(""),
  search = ref(""),
  localPage = ref("");
const page = computed(() =>
  props.privateBase ? localPage.value : String(route.params.pageSlug || ""),
);
const index = ref<ReaderIndex>(),
  article = ref<Article>(),
  graph = ref<Graph>({ nodes: [], edges: [] }),
  matches = ref<PageLink[]>([]);
const busy = ref(false),
  error = ref("");
let ctl: AbortController | undefined,
  timer: ReturnType<typeof setInterval> | undefined;
function clear() {
  index.value = undefined;
  article.value = undefined;
  matches.value = [];
  graph.value = { nodes: [], edges: [] };
}
async function refresh(reset: boolean) {
  ctl?.abort();
  const current = new AbortController();
  ctl = current;
  if (reset) {
    clear();
    busy.value = true;
  }
  error.value = "";
  try {
    const selected = page.value,
      root = base.value;
    const [idx, doc, edges, results] = await Promise.all([
      readSpace<ReaderIndex>(root, "", current.signal),
      selected
        ? readSpace<Article>(
            root,
            "/pages/" + encodeURIComponent(selected),
            current.signal,
          )
        : undefined,
      !selected ? readSpace<Graph>(root, "/graph", current.signal) : undefined,
      !selected && search.value
        ? readSpace<ReaderIndex>(
            root,
            "/search?q=" + encodeURIComponent(search.value),
            current.signal,
          )
        : undefined,
    ]);
    if (ctl !== current) return;
    index.value = idx;
    article.value = doc;
    matches.value = (results || idx).pages;
    graph.value = edges || { nodes: [], edges: [] };
    if (reset && /^#source-[1-9]\d*$/.test(route.hash)) {
      await nextTick();
      document.getElementById(route.hash.slice(1))?.scrollIntoView();
    }
  } catch {
    if (ctl === current && !current.signal.aborted) {
      clear();
      error.value = t("spaces.unavailable");
    }
  } finally {
    if (ctl === current) busy.value = false;
  }
}
function find() {
  if (search.value === query.value.trim()) {
    void refresh(true);
  } else search.value = query.value.trim();
}
function openPage(slug: string) {
  if (props.privateBase) localPage.value = slug;
  else void router.push(pageURL(slug));
}
function pageTitle(slug: string) {
  return index.value?.pages.find((p) => p.slug === slug)?.title || slug;
}
function visible() {
  if (!document.hidden) void refresh(false);
}
watch([base, page, search], () => void refresh(true), { immediate: true });
onMounted(() => {
  document.addEventListener("visibilitychange", visible);
  timer = setInterval(visible, 30000);
});
onBeforeUnmount(() => {
  ctl?.abort();
  clearInterval(timer);
  document.removeEventListener("visibilitychange", visible);
});
</script>
<style scoped>
.space-reader {
  max-width: 800px;
  margin: 0 auto;
  padding: clamp(18px, 4vw, 44px);
  line-height: 1.65;
  overflow-wrap: anywhere;
  color: var(--sb-text);
}
.reader-header {
  border-bottom: 1px solid var(--sb-border);
  padding-bottom: 12px;
}
.space-reader h1 {
  font-size: clamp(26px, 5vw, 38px);
  line-height: 1.25;
}
.space-reader h2 {
  font-size: 19px;
  margin-top: 28px;
}
.space-reader a {
  color: var(--sb-accent);
  text-decoration: underline;
  text-underline-offset: 3px;
}
</style>
