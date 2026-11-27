<template>
  <n-space vertical size="large">
    <n-alert v-if="error" type="error">{{ error }}</n-alert>
    <n-card v-if="editor" size="small" :title="t('spaces.draft')">
      <n-space vertical
        ><n-form @submit.prevent="draft">
          <n-form-item :label="t('spaces.page_title')"
            ><n-input v-model:value="title" :maxlength="140"
          /></n-form-item>
          <n-form-item :label="t('spaces.slug')"
            ><n-input
              v-model:value="slug"
              :maxlength="64"
              placeholder="release-notes"
          /></n-form-item>
          <n-form-item label="Markdown"
            ><n-input
              v-model:value="markdown"
              type="textarea"
              :autosize="{ minRows: 5, maxRows: 14 }"
          /></n-form-item>
          <n-form-item :label="t('spaces.links')"
            ><n-select
              v-model:value="links"
              multiple
              tag
              filterable
              :options="linkOptions"
              :placeholder="t('spaces.link_hint')"
          /></n-form-item>
          <n-form-item :label="t('spaces.sources')"
            ><n-select v-model:value="asset" filterable :options="chatOptions"
          /></n-form-item>
          <n-empty
            v-if="asset && !loadingEvidence && !available.length"
            :description="t('spaces.no_evidence')"
          />
          <n-list
            ><n-list-item
              v-for="e in available"
              :key="e.asset_id + ':' + e.message_id"
            >
              <n-checkbox
                :checked="chosen(e)"
                @update:checked="(v: boolean) => select(e, v)"
                >{{ e.text }}</n-checkbox
              >
            </n-list-item></n-list
          >
          <n-form-item
            v-for="e in evidence"
            :key="key(e)"
            :label="t('spaces.excerpt') + ' · ' + e.message_id"
            ><n-input
              v-model:value="e.excerpt"
              :placeholder="t('spaces.excerpt_hint')"
          /></n-form-item>
          <n-form-item :label="t('spaces.graph')" :show-feedback="false">
            <n-dynamic-input v-model:value="graph" :on-create="newGraphItem" :max="64">
              <template #default="{ value }">
                <n-space vertical>
                  <n-select v-model:value="value.kind" :options="graphKinds" />
                  <n-input
                    v-model:value="value.label"
                    :maxlength="200"
                    :placeholder="t('spaces.graph_label')"
                    :input-props="{ 'aria-label': t('spaces.graph_label') }"
                  />
                  <n-select
                    v-if="value.kind === 'relation'"
                    v-model:value="value.target"
                    tag
                    filterable
                    :options="linkOptions"
                    :placeholder="t('spaces.graph_target')"
                  />
                  <n-input
                    v-else
                    v-model:value="value.date"
                    :maxlength="10"
                    :placeholder="t('spaces.graph_date')"
                    :input-props="{ 'aria-label': t('spaces.graph_date') }"
                  />
                  <n-select
                    v-model:value="value.citation"
                    filterable
                    :options="citationOptions"
                    :placeholder="t('spaces.citations')"
                  />
                </n-space>
              </template>
            </n-dynamic-input>
          </n-form-item>
          <n-button
            attr-type="submit"
            type="primary"
            :loading="busy"
            :disabled="
              !slug || !title.trim() || !markdown.trim() || !evidence.length || !graphValid
            "
            >{{ t("spaces.draft") }}</n-button
          >
        </n-form></n-space
      >
    </n-card>
    <n-card size="small" :title="t('spaces.revisions')"
      ><template #header-extra
        ><n-button size="small" @click="load">{{
          t("flows.refresh")
        }}</n-button></template
      >
      <n-empty
        v-if="!revisions.length"
        :description="t('spaces.empty')"
      /><n-collapse>
        <n-collapse-item
          v-for="rev in revisions"
          :key="rev.id"
          :title="
            (rev.title || t('spaces.unavailable')) + ' · ' + state(rev.status)
          "
          :name="rev.id"
        >
          <template v-if="rev.status !== 'unavailable'"
            ><WikiMarkdown :text="rev.markdown" />
            <n-list
              ><n-list-item v-for="e in rev.evidence || []" :key="key(e)">{{
                e.excerpt || e.text || t("spaces.verified")
              }}</n-list-item></n-list
            >
            <p v-if="rev.links?.length">
              {{ t("spaces.links") }} · {{ rev.links.join(", ") }}
            </p>
            <n-list v-if="rev.graph?.length">
              <n-list-item v-for="(item, i) in rev.graph" :key="i">
                {{ item.label }} · {{ item.target || item.date }} [{{ item.evidence }}]
              </n-list-item>
            </n-list>
            <n-space>
              <n-button v-if="editor" size="small" @click="revise(rev)">{{
                t("spaces.revise")
              }}</n-button>
              <template
                v-if="
                  reviewer &&
                  rev.status === 'draft' &&
                  rev.author_id !== session?.user_id
                "
                ><n-button :disabled="busy" @click="review(rev, true)">{{
                  t("spaces.approve")
                }}</n-button>
                <n-button :disabled="busy" @click="review(rev, false)">{{
                  t("spaces.reject")
                }}</n-button></template
              >
            </n-space>
          </template>
        </n-collapse-item>
      </n-collapse>
    </n-card>
    <n-card v-if="admin" size="small" :title="t('spaces.publish')">
      <p>
        {{
          space.enabled
            ? t("spaces.publish_public")
            : t("spaces.publish_private")
        }}
      </p>
      <n-form-item :label="t('spaces.manifest')"
        ><n-select
          v-model:value="manifest"
          multiple
          :options="
            approved.map((r) => ({
              label: r.title + ' · ' + r.slug + ' · ' + r.id.slice(-6),
              value: r.id,
            }))
          "
      /></n-form-item>
      <n-space
        ><n-popconfirm @positive-click="publish"
          ><template #trigger
            ><n-button type="primary" :disabled="busy || !validManifest">{{
              t("spaces.publish")
            }}</n-button></template
          >{{ t("spaces.publish_confirm") }}</n-popconfirm
        >
        <n-popconfirm v-if="space.current" @positive-click="withdraw"
          ><template #trigger
            ><n-button :disabled="busy">{{
              t("spaces.withdraw")
            }}</n-button></template
          >{{ t("spaces.withdraw_confirm") }}</n-popconfirm
        ></n-space
      >
      <n-list
        ><n-list-item v-for="pub in history" :key="pub.id"
          ><n-space justify="space-between" align="center"
            ><span
              >{{ new Date(pub.created_at).toLocaleString() }} ·
              {{ pub.action }} · {{ pub.id.slice(-8) }}</span
            >
            <n-popconfirm
              v-if="pub.id !== space.current && pub.action !== 'withdraw'"
              @positive-click="rollback(pub.id)"
              ><template #trigger
                ><n-button size="small" :disabled="busy">{{
                  t("spaces.rollback")
                }}</n-button></template
              >{{ t("spaces.publish_confirm") }}</n-popconfirm
            >
          </n-space></n-list-item
        ></n-list
      >
    </n-card>
  </n-space>
</template>
<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import { computed, onMounted, ref, watch } from "vue";
import { useMessage } from "naive-ui";
import {
  spaceGet,
  spaceWrite,
  newSpaceKey,
  type WikiSpace,
  type Evidence,
  type GraphItem,
  type Revision,
  type Publication,
} from "@/api/wiki-spaces";
import { listManagedChats, type ManagedChat } from "@/api/onboarding";
import { useAuthSession } from "@/api/auth";
import { useI18n } from "@/i18n";
import { saveError } from "@/composables/autosave";
import WikiMarkdown from "./WikiMarkdown.vue";
const props = defineProps<{
    base: string;
    cid: string;
    space: WikiSpace;
    editor: boolean;
    reviewer: boolean;
    admin: boolean;
  }>(),
  emit = defineEmits<{ changed: [] }>();
const { t } = useI18n(),
  { session } = useAuthSession(),
  message = useMessage();
const title = ref(""),
  slug = ref(""),
  markdown = ref(""),
  links = ref<string[]>([]),
  evidence = ref<Evidence[]>([]);
type GraphDraft = Omit<GraphItem, "evidence"> & { citation: string | null };
const graph = ref<GraphDraft[]>([]);
const asset = ref(""),
  available = ref<Evidence[]>([]),
  chats = ref<ManagedChat[]>([]),
  loadingEvidence = ref(false),
  busy = ref(false),
  error = ref("");
const revisions = ref<Revision[]>([]),
  history = ref<Publication[]>([]),
  manifest = ref<string[]>([]);
const approved = computed(() =>
  revisions.value.filter((r) => r.status === "approved"),
);
const validManifest = computed(
  () =>
    manifest.value.length > 0 &&
    new Set(
      manifest.value.map((id) => approved.value.find((x) => x.id === id)?.slug),
    ).size === manifest.value.length,
);
const chatOptions = computed(() =>
  chats.value.map((c) => ({
    label: getChannelName(c.telegram_chat_id, c.username, c.title),
    value: c.id,
  })),
);
const linkOptions = computed(() =>
  Array.from(new Set(revisions.value.map((r) => r.slug).filter(Boolean))).map(
    (value) => ({ label: value, value }),
  ),
);
const key = (e: Evidence) => e.asset_id + ":" + e.message_id;
const graphKinds = computed(() => [
  { label: t("spaces.graph_relation"), value: "relation" },
  { label: t("spaces.graph_event"), value: "event" },
]);
const citationOptions = computed(() =>
  evidence.value.map((e, i) => ({
    label: `[${i + 1}] ${e.excerpt || e.text || e.message_id}`,
    value: key(e),
  })),
);
const graphValid = computed(() =>
  graph.value.every((item) =>
    item.label.trim() && citationOptions.value.some((e) => e.value === item.citation) &&
    (item.kind === "relation"
      ? !!item.target && item.target !== slug.value
      : /^\d{4}-\d{2}-\d{2}$/.test(item.date || "")),
  ),
);
function newGraphItem(): GraphDraft {
  return { kind: "relation", label: "", citation: null, target: "", date: "" };
}
const chosen = (e: Evidence) => evidence.value.some((x) => key(x) === key(e));
function select(e: Evidence, checked: boolean) {
  evidence.value = evidence.value.filter((x) => key(x) !== key(e));
  if (checked) evidence.value.push({ ...e, excerpt: "" });
}
function state(s: string) {
  return ["draft", "approved", "rejected", "unavailable"].includes(s)
    ? t("spaces.state_" + s)
    : s;
}
let fetchSeq = 0,
  lastBody = "",
  lastKey = "";
watch(asset, async (id) => {
  const seq = ++fetchSeq;
  available.value = [];
  if (!id) return;
  loadingEvidence.value = true;
  try {
    const rows = await spaceGet<Evidence[]>(props.base + "/sources/" + id);
    if (seq === fetchSeq) available.value = rows || [];
  } catch (e) {
    if (seq === fetchSeq) error.value = saveError(e) || t("spaces.error");
  } finally {
    if (seq === fetchSeq) loadingEvidence.value = false;
  }
});
async function load() {
  try {
    revisions.value =
      (await spaceGet<Revision[]>(props.base + "/revisions")) || [];
    if (props.admin)
      history.value =
        (await spaceGet<Publication[]>(props.base + "/publications")) || [];
    manifest.value = manifest.value.filter((i) =>
      approved.value.some((r) => r.id === i),
    );
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
  }
}
onMounted(async () => {
  await load();
  if (props.editor) {
    try {
      chats.value =
        (await listManagedChats(props.cid, new AbortController().signal)) || [];
    } catch (e) {
      error.value = saveError(e) || t("spaces.error");
    }
  }
});
async function run(action: () => Promise<unknown>) {
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await action();
    await load();
    emit("changed");
    message.success(t("spaces.saved"));
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
    await load();
    emit("changed");
  } finally {
    busy.value = false;
  }
}
function draft() {
  if (!graphValid.value) return;
  const payload = {
    slug: slug.value,
    title: title.value.trim(),
    markdown: markdown.value,
    links: links.value,
    evidence: evidence.value.map(({ text, ...ref }) => ref),
    graph: graph.value.map((item) => ({
      kind: item.kind,
      label: item.label.trim(),
      evidence: evidence.value.findIndex((entry) => key(entry) === item.citation) + 1,
      ...(item.kind === "relation" ? { target: item.target } : { date: item.date }),
    })),
  };
  const body = JSON.stringify(payload);
  if (lastBody !== body || !lastKey) {
    lastBody = body;
    lastKey = newSpaceKey();
  }
  return run(async () => {
    await spaceWrite("post", props.base + "/revisions", {
      ...payload,
      key: lastKey,
    });
    lastKey = "";
    title.value = "";
    slug.value = "";
    markdown.value = "";
    evidence.value = [];
    links.value = [];
    graph.value = [];
  });
}
function revise(r: Revision) {
  slug.value = r.slug;
  title.value = r.title;
  markdown.value = r.markdown;
  evidence.value = (r.evidence || []).map((x) => ({ ...x }));
  links.value = [...(r.links || [])];
  graph.value = (r.graph || []).map(({ evidence: position, ...item }) => {
    const ref = evidence.value[position - 1];
    return { ...item, citation: ref ? key(ref) : null };
  });
  window.scrollTo({ top: 0, behavior: "smooth" });
}
function review(r: Revision, approve: boolean) {
  return run(() =>
    spaceWrite("post", props.base + "/revisions/" + r.id + "/review", {
      approve,
    }),
  );
}
function publish() {
  return run(() =>
    spaceWrite("post", props.base + "/publications", {
      version: props.space.version,
      revisions: manifest.value,
    }),
  );
}
function withdraw() {
  return run(() =>
    spaceWrite("post", props.base + "/withdraw", {
      version: props.space.version,
    }),
  );
}
function rollback(id: string) {
  return run(() =>
    spaceWrite("post", props.base + "/publications/" + id + "/rollback", {
      version: props.space.version,
    }),
  );
}
</script>
