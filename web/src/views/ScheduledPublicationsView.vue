<template>
  <div class="publication-view">
    <header class="page-head">
      <div>
        <h2 class="page-title">{{ tt("title") }}</h2>
        <p class="page-subtitle">{{ tt("description") }}</p>
      </div>
      <n-button type="primary" :disabled="!channels.length || loading" @click="edit()">{{ tt("new") }}</n-button>
    </header>

    <n-card class="panel-card">
      <div class="community-filter">
        <n-select v-model:value="community" :options="communityOptions" :aria-label="tt('community')"
          :placeholder="tt('community')" :loading="loadingCommunities" />
        <n-button secondary :disabled="!community || loading" @click="load">{{ tt("refresh") }}</n-button>
      </div>
      <n-alert v-if="listError" type="error" :title="listError">
        <n-button size="small" secondary @click="community ? load() : loadCommunities()">{{ tt("retry") }}</n-button>
      </n-alert>
      <n-empty v-else-if="!loading && !loadingCommunities && !community" :description="tt('no_communities')" />
      <n-empty v-else-if="!loading && community && !rows.length" :description="channels.length ? tt('empty') : tt('no_channels')">
        <template #extra>
          <n-button v-if="channels.length" quaternary @click="edit()">{{ tt("new") }}</n-button>
        </template>
      </n-empty>
      <n-data-table v-else-if="community" remote size="small" :columns="columns" :data="rows"
        :loading="loading" :scroll-x="720" :row-key="rowKey"
        :pagination="{ page, pageSize: 20, itemCount: total, onUpdatePage: changePage }" />
    </n-card>

    <n-card v-if="editing" :title="original ? tt('edit') : tt('new')" class="panel-card">
      <section ref="editorRegion" class="editor-region" tabindex="-1" :aria-label="original ? tt('edit') : tt('new')">
        <n-form label-placement="top" @submit.prevent="save">
          <div class="schedule-fields">
            <n-form-item :label="tt('channel')">
              <n-select v-model:value="asset" :options="channelOptions" :aria-label="tt('channel')" filterable />
            </n-form-item>
            <n-form-item :label="tt('time') + ' (' + timezone + ')'">
              <n-date-picker v-model:value="publishAt" type="datetime" :aria-label="tt('time')" />
            </n-form-item>
          </div>
          <n-form-item :label="tt('content')">
            <div class="editor-fields">
              <div class="format-controls">
                <n-button v-for="tool in formatTools" :key="tool.label" size="small" secondary
                  @mousedown.prevent @click="applyFormat(tool.mark, tool.close)">{{ tt(tool.label) }}</n-button>
              </div>
              <n-input ref="editor" v-model:value="markdown" type="textarea" :aria-label="tt('content')"
                :placeholder="tt('content_hint')" :autosize="{ minRows: 6, maxRows: 14 }" />
            </div>
          </n-form-item>
          <n-alert v-if="actionError" type="error" :title="actionError" />
          <div class="form-actions">
            <n-button quaternary :disabled="saving" @click="editing = false">{{ tt("close") }}</n-button>
            <n-button secondary :loading="previewing" :disabled="!markdown.trim()" @click="showPreview">{{ tt("preview") }}</n-button>
            <n-button type="primary" attr-type="submit" :loading="saving" :disabled="!ready">{{ tt("save") }}</n-button>
          </div>
        </n-form>
        <section v-if="preview" class="message-preview" aria-live="polite">
          <h3>{{ tt("preview") }}</h3>
          <component :is="renderPreview" />
        </section>
      </section>
    </n-card>
  </div>
</template>

<script setup lang="ts">
import { computed, h, nextTick, onScopeDispose, ref, unref, watch, type VNodeChild } from "vue";
import { NButton, NSpace, NTag, useDialog, useMessage, type DataTableColumns, type InputInst } from "naive-ui";
import { useAuthSession } from "@/api/auth";
import { listCommunities } from "@/api/onboarding";
import { cancelPublication, listPublications, previewPublication, savePublication,
  type PublicationChannel, type PublicationEntity, type PublicationPreview, type ScheduledPublication,
} from "@/api/publications";
import { useI18n } from "@/i18n";
import { getChannelName } from "@/utils/formatters";

const { t, locale } = useI18n();
const { session } = useAuthSession();
const tt = (key: string) => t("publishing." + key);
const dialog = useDialog();
const message = useMessage();
const community = ref<string | null>(null);
const communityOptions = ref<{ label: string; value: string }[]>([]);
const channels = ref<PublicationChannel[]>([]);
const rows = ref<ScheduledPublication[]>([]);
const total = ref(0);
const page = ref(1);
const loadingCommunities = ref(false);
const loading = ref(false);
const saving = ref(false);
const previewing = ref(false);
const editing = ref(false);
const listError = ref("");
const actionError = ref("");
const original = ref<ScheduledPublication>();
const asset = ref<string | null>(null);
const markdown = ref("");
const publishAt = ref<number | null>(null);
const preview = ref<PublicationPreview>();
const editor = ref<InputInst>();
const editorRegion = ref<HTMLElement>();
const timezone = Intl.DateTimeFormat().resolvedOptions().timeZone;
const date = computed(() => new Intl.DateTimeFormat(locale.value, { dateStyle: "medium", timeStyle: "short" }));
const channelOptions = computed(() => channels.value.map(c => ({
  label: getChannelName(c.telegram_chat_id, c.username, c.title), value: c.id,
})));
const ready = computed(() => !!community.value && !!asset.value && !!publishAt.value && !!markdown.value.trim());
const rowKey = (row: ScheduledPublication) => row.id;
let request: AbortController | undefined;
let identityGeneration = 0;
let draftGeneration = 0;
let key = "";

function errorText(err: unknown, fallback: string): string {
  const response = (err as { response?: { data?: { message?: string } } })?.response?.data;
  return response?.message || tt(fallback);
}
async function loadCommunities() {
  const generation = ++identityGeneration;
  request?.abort();
  community.value = null;
  communityOptions.value = [];
  rows.value = [];
  channels.value = [];
  total.value = 0;
  loading.value = false;
  listError.value = "";
  loadingCommunities.value = true;
  try {
    const data = await listCommunities();
    if (generation !== identityGeneration) return;
    communityOptions.value = data.items.map(c => ({ label: c.name, value: c.id }));
    community.value = data.items[0]?.id ?? null;
  } catch (err) {
    if (generation === identityGeneration) listError.value = errorText(err, "load_error");
  } finally {
    if (generation === identityGeneration) loadingCommunities.value = false;
  }
}
async function load() {
  const id = community.value;
  if (!id) return;
  request?.abort();
  const current = new AbortController();
  request = current;
  loading.value = true;
  listError.value = "";
  try {
    const listed = await listPublications(id, (page.value - 1) * 20, current.signal);
    if (!current.signal.aborted) {
      rows.value = listed.items;
      channels.value = listed.channels;
      total.value = listed.total;
    }
  } catch (err) {
    if (!current.signal.aborted) listError.value = errorText(err, "load_error");
  } finally {
    if (!current.signal.aborted) loading.value = false;
  }
}
function changePage(value: number) {
  page.value = value;
  void load();
}
watch(community, () => {
  request?.abort();
  draftGeneration++;
  editing.value = false;
  rows.value = [];
  channels.value = [];
  total.value = 0;
  page.value = 1;
  void load();
});
watch(() => session.value?.tenant_id, loadCommunities, { immediate: true });
watch(markdown, () => { preview.value = undefined; });
onScopeDispose(() => {
  identityGeneration++;
  draftGeneration++;
  request?.abort();
});

const formatTools = [
  { label: "bold", mark: "**", close: "**" },
  { label: "italic", mark: "*", close: "*" },
  { label: "strike", mark: "~~", close: "~~" },
  { label: "code", mark: "`", close: "`" },
  { label: "link", mark: "[", close: "](https://)" },
];
async function applyFormat(open: string, close: string) {
  const input = unref(editor.value?.textareaElRef);
  const start = input?.selectionStart ?? markdown.value.length;
  const end = input?.selectionEnd ?? start;
  markdown.value = markdown.value.slice(0, start) + open + markdown.value.slice(start, end) + close + markdown.value.slice(end);
  await nextTick();
  const field = unref(editor.value?.textareaElRef);
  field?.focus();
  field?.setSelectionRange(start + open.length, end + open.length);
}
function edit(row?: ScheduledPublication) {
  draftGeneration++;
  key = Array.from(crypto.getRandomValues(new Uint8Array(16)), value => value.toString(16).padStart(2, "0")).join("");
  original.value = row;
  asset.value = row?.asset_id ?? channels.value[0]?.id ?? null;
  markdown.value = row?.markdown ?? "";
  publishAt.value = row?.publish_at ?? Math.ceil((Date.now() + 900_000) / 60_000) * 60_000;
  preview.value = undefined;
  actionError.value = "";
  editing.value = true;
  void nextTick(() => {
    editorRegion.value?.focus({ preventScroll: true });
    editorRegion.value?.scrollIntoView({ block: "start" });
  });
}
async function showPreview() {
  if (!community.value) return;
  const generation = draftGeneration;
  const source = markdown.value;
  previewing.value = true;
  actionError.value = "";
  try {
    const result = await previewPublication(community.value, source);
    if (generation === draftGeneration && source === markdown.value) preview.value = result;
  } catch (err) {
    if (generation === draftGeneration) actionError.value = errorText(err, "save_error");
  } finally {
    previewing.value = false;
  }
}
async function save() {
  const id = community.value;
  if (!id || !asset.value || !publishAt.value || saving.value) return;
  const generation = draftGeneration;
  saving.value = true;
  actionError.value = "";
  try {
    await savePublication(id, { asset_id: asset.value, markdown: markdown.value, publish_at: publishAt.value }, key, original.value);
    if (generation === draftGeneration) {
      editing.value = false;
      message.success(tt("saved"));
      changePage(1);
    }
  } catch (err) {
    if (generation === draftGeneration) actionError.value = errorText(err, "save_error");
  } finally {
    saving.value = false;
  }
}
function cancel(row: ScheduledPublication) {
  dialog.warning({
    title: tt("cancel_publication"),
    content: tt("cancel_confirm"),
    positiveText: tt("cancel_publication"),
    negativeText: tt("close"),
    async onPositiveClick() {
      try {
        await cancelPublication(row.community_id, row);
        if (community.value === row.community_id) await load();
      } catch (err) {
        message.error(errorText(err, "save_error"));
      }
    },
  });
}
const columns = computed<DataTableColumns<ScheduledPublication>>(() => [
  { title: tt("channel"), key: "asset_id", minWidth: 155,
    render: row => channelOptions.value.find(c => c.value === row.asset_id)?.label ?? tt("channel_unavailable") },
  { title: tt("content"), key: "markdown", width: 245, ellipsis: { tooltip: true } },
  { title: tt("time"), key: "publish_at", width: 172, render: row => date.value.format(row.publish_at) },
  { title: tt("status"), key: "state", minWidth: 170, render: row => h("div", { title: row.result_code ? tt("result_" + row.result_code) : undefined },
    [
      h(NTag, { size: "small", round: true, type: row.state === "published" ? "success" :
        row.state === "unknown" || row.state === "failed" ? "warning" : "default" }, () => tt(row.state)),
      row.state === "unknown" ? h("div", { class: "publication-note" }, tt("result_unconfirmed_send")) : null,
    ]) },
  { title: tt("actions"), key: "actions", minWidth: 140, render: row => row.state === "scheduled" ? h(NSpace, { size: 4 }, () => [
    h(NButton, { size: "small", quaternary: true, onClick: () => edit(row) }, () => tt("edit")),
    h(NButton, { size: "small", quaternary: true, onClick: () => cancel(row) }, () => tt("cancel_publication")),
  ]) : row.telegram_message_id ? "‎#" + row.telegram_message_id : "" },
]);

interface SpanNode {
  start: number;
  end: number;
  children: SpanNode[];
  entity?: PublicationEntity;
}
const tags: Record<string, string> = {
  bold: "strong", italic: "em", strikethrough: "s", underline: "u", code: "code", pre: "pre", blockquote: "blockquote",
};
function renderPreview(): VNodeChild {
  const current = preview.value;
  if (!current) return null;
  const root: SpanNode = { start: 0, end: current.text.length, children: [] };
  const stack = [root];
  const entities = [...current.entities].sort((a, b) => a.offset - b.offset || b.length - a.length);
  for (const entity of entities) {
    const end = entity.offset + entity.length;
    if (entity.offset < 0 || entity.length < 1 || end > root.end) continue;
    while (stack.length > 1 && entity.offset >= stack[stack.length - 1].end) stack.pop();
    const parent = stack[stack.length - 1];
    if (end > parent.end) continue;
    const child: SpanNode = { start: entity.offset, end, entity, children: [] };
    parent.children.push(child);
    stack.push(child);
  }
  function nodes(span: SpanNode): VNodeChild {
    const content: VNodeChild[] = [];
    let offset = span.start;
    for (const child of span.children) {
      content.push(current!.text.slice(offset, child.start), nodes(child));
      offset = child.end;
    }
    content.push(current!.text.slice(offset, span.end));
    const entity = span.entity;
    if (entity?.type === "text_link" && /^https?:\/\//i.test(entity.url ?? "")) {
      return h("a", { href: entity.url, rel: "noopener noreferrer", target: "_blank" }, content);
    }
    return h(entity ? (tags[entity.type] ?? "span") : "div",
      entity?.type === "spoiler" ? { class: "preview-spoiler" } : {}, content);
  }
  return nodes(root);
}
</script>

<style scoped>
.publication-view { display: grid; grid-template-columns: minmax(0, 1fr); min-width: 0; gap: 16px; }
.publication-view .panel-card { min-width: 0; }
.page-head, .community-filter, .format-controls, .form-actions { display: flex; gap: 12px; align-items: flex-start; flex-wrap: wrap; }
.page-head { justify-content: space-between; }
.community-filter { margin-bottom: 16px; }
.community-filter .n-select { width: min(100%, 18rem); }
.schedule-fields { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(100%, 16rem), 1fr)); gap: 16px; }
.schedule-fields .n-date-picker, .editor-fields { width: 100%; }
.editor-fields { display: grid; gap: 8px; }
.editor-region { scroll-margin-top: 90px; }
.publication-view :deep(.publication-note) { margin-top: 4px; font-size: 0.8rem; color: var(--md-sys-color-on-surface-variant); }
.format-controls { gap: 6px; }
.form-actions { justify-content: flex-end; margin-top: 12px; }
.message-preview { margin-top: 16px; padding-top: 12px; white-space: pre-wrap; overflow-wrap: anywhere; border-top: 1px solid var(--md-sys-color-outline-variant); }
.message-preview h3 { font-size: 1rem; margin: 0 0 8px; }
.message-preview :deep(pre) { overflow-x: auto; padding: 8px; }
.message-preview :deep(.preview-spoiler) { border-bottom: 1px dotted currentColor; }
</style>
