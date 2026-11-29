<template>
  <section class="mt-md">
    <n-space align="center" justify="space-between">
      <n-radio-group :value="queue" @update:value="changeQueue">
        <n-radio-button value="open">{{ t("members.appeal.open") }}</n-radio-button>
        <n-radio-button value="resolved">{{ t("members.appeal.resolved") }}</n-radio-button>
      </n-radio-group>
      <n-button secondary size="small" :loading="loading" @click="load">{{ t("mguard.reload") }}</n-button>
    </n-space>
    <n-alert v-if="listError" type="error" class="mt-md">{{ t(listError) }}</n-alert>
    <n-spin v-else :show="loading" class="mt-md">
      <n-list v-if="page?.items.length">
        <n-list-item v-for="item in page.items" :key="item.id">
          <n-space align="center" justify="space-between">
            <n-space align="center">
              <n-text strong>{{ item.user_id }}</n-text>
              <n-tag size="small">{{ statusLabel(item.status) }}</n-tag>
            </n-space>
            <n-button size="small" secondary @click="open(item)">{{ t("members.appeal.view") }}</n-button>
          </n-space>
        </n-list-item>
      </n-list>
      <n-empty v-else-if="page" :description="t('members.appeal.empty')" />
    </n-spin>
    <n-space v-if="offset > 0 || page?.has_more" justify="end" class="mt-md">
      <n-button size="small" :disabled="offset === 0 || loading" @click="changePage(-1)">{{ t("members.appeal.previous") }}</n-button>
      <n-button size="small" :disabled="!page?.has_more || loading" @click="changePage(1)">{{ t("members.appeal.next") }}</n-button>
    </n-space>

    <n-modal v-model:show="show" preset="card" class="modal-responsive" :title="t('members.appeal.title')">
      <template v-if="selected">
        <n-descriptions :column="1" label-placement="left">
          <n-descriptions-item :label="t('members.user_id')">{{ selected.user_id }}</n-descriptions-item>
          <n-descriptions-item :label="t('members.appeal.status')">{{ statusLabel(selected.status) }}</n-descriptions-item>
        </n-descriptions>
        <n-list class="mt-md">
          <template #header>{{ t("members.appeal.evidence") }}</template>
          <n-list-item v-for="(entry, index) in selected.evidence" :key="index">
            <n-time v-if="Number.isFinite(Date.parse(entry.at))" :time="Date.parse(entry.at)" />
            <div v-if="entry.text" class="appeal-statement">{{ entry.text }}</div>
            <n-space v-if="entry.files?.length" size="small">
              <n-button v-for="file in entry.files" :key="file.index" tag="a" text
                :href="fileURL(selected.id, index, file.index)" download>
                {{ t("members.appeal.file", { index: file.index + 1 }) }}
              </n-button>
            </n-space>
          </n-list-item>
          <n-empty v-if="!selected.evidence.length" :description="t('members.appeal.no_evidence')" />
        </n-list>
        <template v-if="reviewable">
          <n-alert v-if="!page?.linked_telegram" type="info" class="mt-md">
            {{ t("members.appeal.link_required") }}
            <router-link v-if="session?.telegram_link_available" to="/login?link_telegram=1">{{ t("auth.telegram.link") }}</router-link>
          </n-alert>
          <n-form v-else class="mt-md">
            <n-form-item :label="t('members.appeal.action')">
              <n-select v-model:value="action" :options="actions" :disabled="saving || processing" />
            </n-form-item>
            <n-form-item :label="t('members.appeal.reason')">
              <n-input v-model:value="reason" type="textarea" :maxlength="1000" :autosize="{ minRows: 2, maxRows: 5 }"
                :disabled="saving || processing" />
            </n-form-item>
          </n-form>
        </template>
      </template>
      <template #footer>
        <n-space vertical>
          <n-alert v-if="decisionError" type="error">{{ decisionError }}</n-alert>
          <n-alert v-else-if="processing" type="info">{{ t("members.appeal.processing") }}</n-alert>
          <n-space justify="end">
            <n-button @click="show=false">{{ t("onboarding.close") }}</n-button>
            <n-button v-if="reviewable && page?.linked_telegram" type="primary" :loading="saving"
              :disabled="!action || !reason.trim() || processing" @click="decide">
              {{ t("members.appeal.submit") }}
            </n-button>
          </n-space>
        </n-space>
      </template>
    </n-modal>
  </section>
</template>

<script setup lang="ts">
import { computed, onUnmounted, reactive, ref } from "vue";
import { isAxiosError } from "axios";
import { useAuthSession } from "@/api/auth";
import api from "@/api/client";
import { useI18n } from "@/i18n";

interface Evidence {
  text: string;
  at: string;
  files?: { index: number; kind: string }[];
}
interface Appeal { id: string; user_id: string; status: string; revision: number; evidence: Evidence[] }
interface AppealPage { items: Appeal[]; has_more: boolean; linked_telegram: boolean }
interface Receipt { id: string; status: string; appeal_status: string; error?: string }

const props = defineProps<{ base: string }>();
const { t } = useI18n();
const { session } = useAuthSession();
const queue = ref("open");
const offset = ref(0);
const page = ref<AppealPage>();
const loading = ref(false);
const listError = ref("");
const selected = ref<Appeal>();
const show = ref(false);
const action = ref<string | null>(null);
const reason = ref("");
const savingIDs = reactive(new Set<string>());
const processingIDs = reactive(new Set<string>());
const decisionErrors = reactive(new Map<string, string>());
const saving = computed(() => !!selected.value && savingIDs.has(selected.value.id));
const processing = computed(() => !!selected.value && processingIDs.has(selected.value.id));
const decisionError = computed(() => decisionErrors.get(selected.value?.id ?? "") ?? "");
const reviewable = computed(() => !!selected.value && ["submitted", "pending", "need_info"].includes(selected.value.status));
const actions = computed(() => ["approve", "reject", "more"].map(value => ({ value, label: t("members.appeal." + value) })));
const life = new AbortController();
let listRequest: AbortController | undefined;
const timers = new Map<string, ReturnType<typeof setTimeout>>();
let requestKey = "";

function statusLabel(status: string) {
  const key = "members.appeal.state." + status;
  const label = t(key);
  return label === key ? t("members.appeal.unknown") : label;
}

function errorText(error: unknown) {
  const code = isAxiosError(error) ? error.response?.data?.code : "";
  if (code === "APPEAL_WORKER_UNAVAILABLE" || code === "MANAGED_GUARD_UNAVAILABLE") return "members.appeal.unavailable";
  if (code === "FORBIDDEN" || code === "APPEAL_REVIEW_FORBIDDEN") return "members.forbidden";
  if (code === "APPEAL_TELEGRAM_REQUIRED") return "members.appeal.link_required";
  if (code === "APPEAL_DECISION_REJECTED") return "mguard.conflict";
  return "mguard.error";
}

async function load() {
  listRequest?.abort();
  const controller = new AbortController();
  listRequest = controller;
  loading.value = true;
  listError.value = "";
  try {
    const response = await api.get<{ data: AppealPage }>(props.base + "/appeals", {
      params: { resolved: queue.value === "resolved", offset: offset.value },
      signal: controller.signal,
    });
    if (!controller.signal.aborted) page.value = response.data.data;
  } catch (e) {
    if (!controller.signal.aborted) listError.value = errorText(e);
  } finally {
    if (!controller.signal.aborted) loading.value = false;
  }
}

function changeQueue(value: string) {
  queue.value = value;
  offset.value = 0;
  page.value = undefined;
  void load();
}

function changePage(step: number) {
  offset.value = Math.max(0, offset.value + step * 15);
  page.value = undefined;
  void load();
}

function fileURL(id: string, evidence: number, file: number) {
  return "/api" + props.base + "/appeals/" + encodeURIComponent(id) + "/files/" + evidence + "/" + file;
}

function newRequestKey() {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, "0")).join("");
}

function open(item: Appeal) {
  selected.value = item;
  action.value = null;
  reason.value = "";
  requestKey = newRequestKey();
  show.value = true;
}

async function decide() {
  const item = selected.value;
  if (!item || !action.value || saving.value || processing.value || !reason.value.trim()) return;
  savingIDs.add(item.id);
  decisionErrors.delete(item.id);
  try {
    const { data } = await api.post<{ data: Receipt }>(props.base + "/appeals/" + item.id + "/decision", {
      action: action.value, revision: item.revision, reason: reason.value.trim(), request_key: requestKey,
    }, { signal: life.signal });
    if (!life.signal.aborted) {
      processingIDs.add(item.id);
      void readReceipt(item.id, data.data.id);
    }
  } catch (e) {
    if (!life.signal.aborted) decisionErrors.set(item.id, t(errorText(e)));
  } finally {
    savingIDs.delete(item.id);
  }
}

async function readReceipt(appeal: string, id: string) {
  timers.delete(appeal);
  try {
    const { data } = await api.get<{ data: Receipt }>(props.base + "/appeals/" + appeal + "/requests/" + id, { signal: life.signal });
    if (life.signal.aborted) return;
    const receipt = data.data;
    if (receipt.status === "pending" || receipt.appeal_status === "executing") {
      timers.set(appeal, setTimeout(() => { void readReceipt(appeal, id); }, 2500));
      return;
    }
    processingIDs.delete(appeal);
    if (selected.value && selected.value.id === appeal) {
      selected.value = { ...selected.value, status: receipt.appeal_status };
      requestKey = newRequestKey();
    }
    decisionErrors.set(appeal, receipt.error || (receipt.status === "failed" ? t("mguard.error") : ""));
    await load();
    const updated = page.value?.items.find(item => item.id === appeal);
    if (updated && selected.value?.id === appeal) selected.value = updated;
  } catch (e) {
    if (life.signal.aborted) return;
    processingIDs.delete(appeal);
    decisionErrors.set(appeal, t(errorText(e)));
    void load();
  }
}

void load();
onUnmounted(() => {
  life.abort();
  listRequest?.abort();
  for (const timer of timers.values()) clearTimeout(timer);
});
</script>

<style scoped>
.appeal-statement {
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
</style>
