<template>
  <div class="submission-review">
    <header class="page-head">
      <div>
        <h2 class="page-title">{{ tt("title") }}</h2>
        <p class="page-subtitle">{{ tt("description") }}</p>
      </div>
      <n-button secondary :disabled="!community" :loading="loading" @click="load">{{ tt("refresh") }}</n-button>
    </header>

    <n-card class="panel-card">
      <div class="filters">
        <n-select v-model:value="community" :options="communityOptions"
          :placeholder="tt('community')" :aria-label="tt('community')" :loading="loadingCommunities" />
        <n-select v-model:value="filter" :options="statuses" :aria-label="tt('status')" />
      </div>
      <n-alert v-if="listError" type="error" :title="listError">
        <n-button secondary size="small" @click="community ? load() : loadCommunities()">{{ tt("retry") }}</n-button>
      </n-alert>
      <n-empty v-else-if="!loading && !loadingCommunities && !items.length" :description="community ? tt('empty') : tt('no_community')" />
      <n-data-table v-else-if="community" remote size="small" :data="items" :columns="columns"
        :loading="loading" :scroll-x="narrow ? undefined : 790" :row-key="rowKey"
        :pagination="{ page, pageSize: 20, itemCount: total, onUpdatePage: changePage }" />
    </n-card>

    <n-card v-if="opening || detail || detailError" :title="tt('detail')" class="panel-card">
      <section ref="detailSection" tabindex="-1" :aria-label="tt('detail')">
        <n-skeleton v-if="opening" text :repeat="3" />
        <n-alert v-else-if="detailError" type="error" :title="detailError" />
        <template v-else-if="detail">
          <div class="detail-head">
            <h3>{{ detail.title }}</h3>
            <n-tag round size="small" :type="statusColor(detail.status)">{{ tt(detail.status) }}</n-tag>
          </div>
          <div class="detail-meta">
            <span>{{ detail.submitter_name || tt("unknown_author") }}</span>
            <span>{{ channelLabel(detail) }}</span>
            <span v-if="detail.is_anonymous">{{ tt("anonymous") }}</span>
          </div>
          <p class="submission-body">{{ detail.content }}</p>
          <div v-if="detail.media_count" class="media-section">
            <div class="media-picker">
              <n-button v-for="index in detail.media_count" :key="index" secondary size="small"
                :loading="mediaLoading === index - 1" @click="openMedia(index - 1)">
                {{ t("submission_review.attachment", { number: index }) }}
              </n-button>
            </div>
            <n-alert v-if="mediaError" type="error" :title="mediaError" />
            <template v-else-if="media">
              <img v-if="media.type.startsWith('image/')" class="preview-media" :src="media.url" :alt="tt('media_preview')" />
              <video v-else-if="media.type.startsWith('video/')" class="preview-media" :src="media.url" controls />
              <audio v-else-if="media.type.startsWith('audio/')" :src="media.url" controls />
              <a :href="media.url" :download="tt('media_filename')" class="media-download">{{ tt("download") }}</a>
            </template>
          </div>
          <n-alert v-if="detail.status === 'approved'" type="warning" :title="tt('confirm_receipt')" />
          <n-alert v-else-if="detail.status === 'pending' && !canPublish" type="info" :title="tt('publisher_unavailable')" />
          <div class="review-actions" v-if="detail.status === 'pending'">
            <n-button secondary :disabled="acting" @click="confirm('reject')">{{ tt("reject") }}</n-button>
            <n-button v-if="detail.is_anonymous && detail.submitter_name.trim()" secondary :disabled="acting || !canPublish" @click="confirm('approve_with_signature')">
              {{ tt("signature") }}
            </n-button>
            <n-button type="primary" :disabled="acting || !canPublish" @click="confirm('approve')">{{ tt("approve") }}</n-button>
          </div>
        </template>
      </section>
    </n-card>
  </div>
</template>

<script setup lang="ts">
import { computed, h, nextTick, onScopeDispose, ref, watch } from "vue";
import { NButton, NTag, useDialog, useMessage, type DataTableColumns } from "naive-ui";
import { useAuthSession } from "@/api/auth";
import { listCommunities, type ManagedChat } from "@/api/onboarding";
import { getSubmission, getSubmissionMedia, listSubmissions, reviewSubmission,
  type ReviewDecision, type SubmissionReviewItem, type SubmissionStatus } from "@/api/submission-review";
import { useI18n } from "@/i18n";
import { getChannelName } from "@/utils/formatters";
import { channelReferenceKey } from "@/utils/monitoring-channels";

const { t, locale } = useI18n();
const { session } = useAuthSession();
const tt = (key: string) => t("submission_review." + key);
const dialog = useDialog();
const message = useMessage();
const community = ref<string | null>(null);
const communityOptions = ref<{ label: string; value: string }[]>([]);
const filter = ref("pending");
const statuses = computed(() => ["pending", "published", "approved", "rejected", "all"].map(value => ({ value, label: tt(value) })));
const channels = ref<ManagedChat[]>([]);
const items = ref<SubmissionReviewItem[]>([]);
const canPublish = ref(false);
const total = ref(0);
const page = ref(1);
const loading = ref(false);
const loadingCommunities = ref(false);
const listError = ref("");
const opening = ref(false);
const detail = ref<SubmissionReviewItem>();
const detailError = ref("");
const detailSection = ref<HTMLElement>();
const media = ref<{ url: string; type: string }>();
const mediaLoading = ref<number>();
const mediaError = ref("");
const acting = ref(false);
const narrowViewport = window.matchMedia("(max-width: 760px)");
const narrow = ref(narrowViewport.matches);
const syncViewport = (event: MediaQueryListEvent) => { narrow.value = event.matches; };
narrowViewport.addEventListener("change", syncViewport);
const rowKey = (row: SubmissionReviewItem) => row.id;
const statusColor = (status: SubmissionStatus) => status === "published" ? "success" : status === "approved" ? "warning" : "default";
const date = computed(() => new Intl.DateTimeFormat(locale.value, { dateStyle: "medium", timeStyle: "short" }));
const labels = computed(() => {
  const index = new Map<string, string>();
  for (const channel of channels.value) {
    const label = getChannelName(channel.telegram_chat_id, channel.username, channel.title);
    index.set(channelReferenceKey(channel.telegram_chat_id), label);
    if (channel.username) index.set(channelReferenceKey("@" + channel.username.replace(/^@/, "")), label);
  }
  return index;
});
function channelLabel(row: SubmissionReviewItem) {
  if (row.telegram_chat_id) {
    const bound = labels.value.get(channelReferenceKey(row.telegram_chat_id));
    if (bound) return bound;
  }
  const reference = row.target_channel;
  if (!reference) return tt("no_target");
  return labels.value.get(channelReferenceKey(reference)) ?? getChannelName(reference);
}

let queueRequest: AbortController | undefined;
let detailRequest: AbortController | undefined;
let mediaRequest: AbortController | undefined;
let identityGeneration = 0;
const reviewErrors: Record<string, string> = {
  SUBMISSION_DENIED: "denied",
  SUBMISSION_MISSING: "missing",
  SUBMISSION_CONFLICT: "conflict",
  SUBMISSION_TARGET: "target",
  SUBMISSION_INPUT: "invalid",
};
function errorText(err: unknown, fallback = "error") {
  const response = (err as { response?: { data?: { code?: string } } })?.response?.data;
  return tt(reviewErrors[response?.code ?? ""] ?? fallback);
}
function clearMedia() {
  mediaRequest?.abort();
  if (media.value) URL.revokeObjectURL(media.value.url);
  media.value = undefined;
  mediaLoading.value = undefined;
  mediaError.value = "";
}
function clearDetail() {
  detailRequest?.abort();
  opening.value = false;
  detail.value = undefined;
  detailError.value = "";
  clearMedia();
}
async function loadCommunities() {
  const generation = ++identityGeneration;
  queueRequest?.abort();
  clearDetail();
  community.value = null;
  communityOptions.value = [];
  items.value = [];
  channels.value = [];
  total.value = 0;
  canPublish.value = false;
  loading.value = false;
  loadingCommunities.value = true;
  listError.value = "";
  try {
    const data = await listCommunities();
    if (generation !== identityGeneration) return;
    communityOptions.value = data.items.map(c => ({ label: c.name, value: c.id }));
    community.value = data.items[0]?.id ?? null;
  } catch (err) {
    if (generation === identityGeneration) listError.value = errorText(err);
  } finally {
    if (generation === identityGeneration) loadingCommunities.value = false;
  }
}
async function load() {
  if (!community.value) return;
  queueRequest?.abort();
  const current = new AbortController();
  queueRequest = current;
  loading.value = true;
  listError.value = "";
  try {
    const data = await listSubmissions(community.value, filter.value, (page.value - 1) * 20, current.signal);
    if (!current.signal.aborted) {
      items.value = data.items;
      channels.value = data.channels ?? [];
      total.value = data.total;
      canPublish.value = data.can_publish;
    }
  } catch (err) {
    if (!current.signal.aborted) listError.value = errorText(err);
  } finally {
    if (!current.signal.aborted) loading.value = false;
  }
}
function changePage(value: number) {
  page.value = value;
  void load();
}
watch([community, filter], () => {
  clearDetail();
  items.value = [];
  channels.value = [];
  total.value = 0;
  canPublish.value = false;
  changePage(1);
});
watch(() => session.value?.tenant_id, loadCommunities, { immediate: true });
onScopeDispose(() => {
  narrowViewport.removeEventListener("change", syncViewport);
  identityGeneration++;
  queueRequest?.abort();
  clearDetail();
});

async function open(row: SubmissionReviewItem) {
  const cid = community.value;
  if (!cid) return;
  clearDetail();
  const current = new AbortController();
  detailRequest = current;
  opening.value = true;
  await nextTick();
  detailSection.value?.focus({ preventScroll: true });
  detailSection.value?.scrollIntoView({ block: "start" });
  try {
    const data = await getSubmission(cid, row.id, current.signal);
    if (!current.signal.aborted) detail.value = data;
  } catch (err) {
    if (!current.signal.aborted) detailError.value = errorText(err);
  } finally {
    if (!current.signal.aborted) opening.value = false;
  }
}
async function openMedia(index: number) {
  const cid = community.value, row = detail.value;
  if (!cid || !row) return;
  clearMedia();
  const current = new AbortController();
  mediaRequest = current;
  mediaLoading.value = index;
  try {
    const blob = await getSubmissionMedia(cid, row.id, index, current.signal);
    if (!current.signal.aborted) media.value = { url: URL.createObjectURL(blob), type: blob.type };
  } catch (err) {
    if (!current.signal.aborted) mediaError.value = errorText(err, "media_error");
  } finally {
    if (!current.signal.aborted) mediaLoading.value = undefined;
  }
}
function confirm(decision: ReviewDecision) {
  const cid = community.value, row = detail.value, generation = identityGeneration;
  if (!cid || !row || acting.value) return;
  const label = decision === "reject" ? "reject" : decision === "approve_with_signature" ? "signature" : "approve";
  dialog.warning({
    title: tt(label),
    content: t("submission_review." + label + "_confirm", { channel: channelLabel(row) }),
    positiveText: tt(label), negativeText: tt("close"),
    async onPositiveClick() {
      if (generation !== identityGeneration || community.value !== cid || detail.value?.id !== row.id || acting.value) return;
      acting.value = true;
      try {
        const updated = await reviewSubmission(cid, row, decision);
        if (generation === identityGeneration && community.value === cid) {
          if (detail.value?.id === row.id) detail.value = updated;
          await load();
        }
      } catch (err) {
        if (generation === identityGeneration) message.error(errorText(err));
      } finally {
        acting.value = false;
      }
    },
  });
}
const columns = computed<DataTableColumns<SubmissionReviewItem>>(() => {
  const status = {
    title: tt("status"), key: "status", width: narrow.value ? 88 : 135,
    render: (row: SubmissionReviewItem) => h(NTag, { size: "small", round: true, type: statusColor(row.status) }, () => tt(row.status)),
  };
  if (narrow.value) {
    return [{
      title: tt("submission"), key: "title",
      render: row => h("div", { class: "queue-entry" }, [
        h(NButton, { text: true, type: "primary", class: "queue-title", onClick: () => void open(row) }, () => row.title),
        h("small", channelLabel(row)),
      ]),
    }, status];
  }
  return [
    { title: tt("submission"), key: "title", minWidth: 230, ellipsis: { tooltip: true } },
    { title: tt("channel"), key: "target_channel", width: 170, render: channelLabel },
    status,
    { title: tt("created"), key: "created_at", width: 160, render: row => row.created_at ? date.value.format(new Date(row.created_at)) : "" },
    { title: tt("detail"), key: "detail", width: 95, render: row => h(NButton, { quaternary: true, size: "small", onClick: () => void open(row) }, () => tt("open")) },
  ];
});
</script>

<style scoped>
.submission-review { display: grid; grid-template-columns: minmax(0, 1fr); min-width: 0; gap: 16px; }
.submission-review .panel-card { min-width: 0; }
.page-head, .filters, .detail-head, .detail-meta, .media-picker, .review-actions { display: flex; align-items: flex-start; gap: 12px; flex-wrap: wrap; }
.page-head, .detail-head { justify-content: space-between; }
.filters, .media-picker { margin-bottom: 14px; }
.filters .n-select { width: min(100%, 15rem); }
.queue-entry { display: grid; gap: 4px; min-width: 0; overflow-wrap: anywhere; }
.queue-entry small { color: var(--md-sys-color-on-surface-variant); }
.queue-title { justify-self: start; text-align: left; }
:deep(.queue-title .n-button__content) { white-space: normal; }
.detail-head h3 { margin: 0; min-width: 0; overflow-wrap: anywhere; }
.detail-meta { margin-top: 8px; color: var(--md-sys-color-on-surface-variant); }
.submission-body { white-space: pre-wrap; overflow-wrap: anywhere; margin: 18px 0; }
.preview-media { display: block; max-width: 100%; max-height: 420px; border-radius: 8px; }
.media-download { display: inline-block; margin: 8px 0; color: var(--md-sys-color-primary); text-underline-offset: 3px; }
.review-actions { justify-content: flex-end; margin-top: 16px; }
section[tabindex] { scroll-margin-top: 90px; }
</style>
