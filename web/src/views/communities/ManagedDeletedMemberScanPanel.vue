<template>
  <n-space vertical class="mt-md">
    <n-alert v-if="!https" type="info">{{ t("members.cleanup_scan.https_required") }}</n-alert>
    <template v-else>
      <n-alert v-if="error || availabilityNotice" :type="error ? 'error' : 'info'">
        {{ t(error || availabilityNotice) }}
      </n-alert>
      <n-select v-if="accountOptions.length && !preview && !cleanupPending" v-model:value="account" :options="accountOptions"
        :placeholder="t('members.cleanup_scan.account')" :aria-label="t('members.cleanup_scan.account')"
        :disabled="Boolean(operation) || active" style="width: min(21rem, 74vw)" />
      <n-checkbox v-if="account && !active && !availabilityNotice && !preview && !cleanupPending" v-model:checked="consent" :disabled="Boolean(operation)">
        {{ t("members.cleanup_scan.consent") }}
      </n-checkbox>
      <n-space align="center">
        <n-button v-if="accountOptions.length && !active && !preview && !cleanupPending" type="primary" :loading="operation === 'start'"
          :disabled="!canStart" @click="start">{{ t("members.cleanup_scan.start") }}</n-button>
        <n-button v-if="active" :loading="operation === 'cancel'" :disabled="Boolean(operation)" @click="cancel">
          {{ t("members.cleanup_scan.cancel") }}
        </n-button>
        <n-button :loading="operation === 'refresh'" :disabled="Boolean(operation)" @click="refresh(true)">
          {{ t("mguard.reload") }}
        </n-button>
      </n-space>
      <template v-if="scan">
        <n-space align="center" size="small" aria-live="polite">
          <n-tag :type="scan.state === 'completed' ? 'success' : scan.state === 'failed' ? 'error' : 'default'">
            {{ t(scan.state === "queued" ? "members.cleanup_scan.pending" : "hosted.state." + scan.state) }}
          </n-tag>
          <span>{{ t("members.cleanup_scan.counts", { seen: scan.seen_count, found: scan.found_count }) }}</span>
        </n-space>
        <n-alert v-if="scanError" type="warning">{{ t(scanError) }}</n-alert>
        <n-space v-if="removal" align="center" size="small" aria-live="polite">
          <n-tag :type="removal.state === 'completed' ? 'success' : removal.state === 'review' ? 'warning' : removal.state === 'failed' ? 'error' : 'default'">
            {{ t("members.cleanup_removal." + removal.state) }}
          </n-tag>
          <span>{{ t("members.cleanup_removal.counts", {
            total: removal.total_count, removed: removal.removed_count,
            skipped: removal.skipped_count, review: removal.review_count,
          }) }}</span>
        </n-space>
        <n-alert v-if="removal?.state === 'review' || removal?.review_count" type="warning">
          {{ t("members.cleanup_removal.inspect") }}
        </n-alert>
        <n-alert v-if="confirmationUnknown" type="warning">{{ t("members.cleanup_removal.unconfirmed") }}</n-alert>
        <n-space v-if="canPrepare || operation === 'prepare'">
          <n-button :loading="operation === 'prepare'" :disabled="!canPrepare" @click="prepareRemoval">
            {{ t("members.cleanup_removal.prepare") }}
          </n-button>
        </n-space>
        <template v-if="preview">
          <n-checkbox v-model:checked="removalConsent" :disabled="Boolean(operation)">
            {{ t("members.cleanup_removal.consent", { count: preview.count }) }}
          </n-checkbox>
          <n-space>
            <n-button type="error" :loading="operation === 'confirm'" :disabled="!canConfirm" @click="confirmRemoval">
              {{ t("members.cleanup_removal.confirm") }}
            </n-button>
            <n-button v-if="!confirmationUnknown" :disabled="Boolean(operation)" @click="clearRemovalPreview">
              {{ t("members.cleanup_removal.back") }}
            </n-button>
          </n-space>
        </template>
      </template>
    </template>
  </n-space>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { isAxiosError } from "axios";
import api from "@/api/client";
import { hostedBots, type HostedBot } from "@/api/hosted-userbots";
import { useI18n } from "@/i18n";

type Scan = {
  id: string;
  account_id: string;
  state: "queued" | "completed" | "cancelled" | "failed";
  seen_count: number;
  found_count: number;
  last_error?: string;
};
type Removal = {
  scan_id: string;
  state: "queued" | "completed" | "review" | "failed" | "unknown";
  total_count: number;
  removed_count: number;
  skipped_count: number;
  review_count: number;
};
type RemovalPreview = { ticket: string; count: number; expires_ms: number };
type Operation = "refresh" | "start" | "cancel" | "prepare" | "confirm";

const props = defineProps<{ base: string; https: boolean }>();
const { t } = useI18n();
const scan = ref<Scan>();
const account = ref<string | null>(null);
const consent = ref(false);
const bots = ref<HostedBot[]>([]);
const enabled = ref<boolean>();
const eligible = ref(false);
const statusReady = ref(false);
const removal = ref<Removal>();
const preview = ref<RemovalPreview>();
const removalReady = ref(false);
const removalConsent = ref(false);
const confirmationUnknown = ref(false);
const operation = ref<Operation>();
const error = ref("");
const active = computed(() => scan.value?.state === "queued");
const cleanupPending = computed(() => removal.value?.state === "queued" || confirmationUnknown.value);
const accountOptions = computed(() => bots.value.map(bot => ({ value: bot.id, label: bot.telegram_id || bot.id })));
const availabilityNotice = computed(() => {
  if (enabled.value === undefined) return "";
  if (!enabled.value) return "members.cleanup_scan.disabled";
  if (!eligible.value) return "members.cleanup_scan.plan_limit";
  if (!bots.value.length) return "members.cleanup_scan.no_account";
  return "";
});
const canStart = computed(() => props.https && !operation.value && !active.value && !cleanupPending.value && !preview.value && consent.value &&
  enabled.value === true && eligible.value && statusReady.value && bots.value.some(bot => bot.id === account.value));
const canPrepare = computed(() => scan.value?.state === "completed" && scan.value.found_count > 0 &&
  bots.value.some(bot => bot.id === scan.value?.account_id) && eligible.value &&
  statusReady.value && removalReady.value && !operation.value && !removal.value && !preview.value && !confirmationUnknown.value);
const canConfirm = computed(() => removalReady.value && !operation.value && !removal.value &&
  !!preview.value && removalConsent.value);
const scanError = computed(() => {
  const reason = scan.value?.last_error;
  switch (reason) {
    case "authorization_changed": return "members.cleanup_scan.access_changed";
    case "scan_limit": return "members.cleanup_scan.scan_limit";
    case "plan_limit": return "members.cleanup_scan.plan_limit";
    case "channel_access_denied": return "members.cleanup_scan.group_access_denied";
    case "telegram_unavailable":
    case "flood_wait":
    case "reauth_required":
    case "identity_mismatch": return "hosted.error." + reason;
    default: return "";
  }
});

let request: AbortController | undefined;
let idempotencyKey = "";

function clearRemovalPreview() {
  preview.value = undefined;
  removalConsent.value = false;
}

async function run(kind: Operation, action: (url: string, signal: AbortSignal) => Promise<void>) {
  if (operation.value || !props.https) return;
  const controller = new AbortController();
  request = controller;
  operation.value = kind;
  error.value = "";
  try {
    await action(props.base + "/deleted-member-scans", controller.signal);
  } catch (cause) {
    if (controller.signal.aborted || (kind === "confirm" && confirmationUnknown.value)) return;
    const code = isAxiosError(cause) ? cause.response?.data?.code : "";
    switch (code) {
      case "DELETED_MEMBER_SCAN_DISABLED": error.value = "members.cleanup_scan.disabled"; break;
      case "DELETED_MEMBER_SCAN_CONFLICT":
      case "DELETED_MEMBER_SCAN_NOT_FOUND": error.value = "members.cleanup_scan.access_changed"; break;
      case "FORBIDDEN":
      case "TELEGRAM_ADMIN_REQUIRED": error.value = "members.forbidden"; break;
      case "MEMBER_BOT_ADMIN_REQUIRED": error.value = "members.bot_admin_required"; break;
      case "MEMBER_BOT_RESTRICT_REQUIRED": error.value = "members.cleanup_removal.bot_restrict"; break;
      case "TELEGRAM_RESTRICT_REQUIRED": error.value = "members.cleanup_removal.actor_restrict"; break;
      case "DELETED_MEMBER_REMOVAL_CONFLICT":
      case "DELETED_MEMBER_REMOVAL_NOT_FOUND":
      case "INVALID_DELETED_MEMBER_REMOVAL":
        removalReady.value = false;
        error.value = "members.cleanup_removal.conflict";
        break;
      case "TELEGRAM_IDENTITY_REQUIRED": error.value = "members.cleanup_scan.identity_required"; break;
      case "USERBOT_PLAN_LIMIT": error.value = "members.cleanup_scan.plan_limit"; break;
      case "HTTPS_REQUIRED": error.value = "members.cleanup_scan.https_required"; break;
      default: error.value = "mguard.error";
    }
  } finally {
    if (!controller.signal.aborted) {
      operation.value = undefined;
      request = undefined;
    }
  }
}

async function refresh(accounts = false) {
  await run("refresh", async (url, signal) => {
    statusReady.value = false;
    removalReady.value = false;
    if (accounts || enabled.value === undefined) {
      const directory = await hostedBots(signal);
      if (signal.aborted) return;
      bots.value = (directory.items ?? []).filter(bot => bot.owned && bot.state === "ready");
      enabled.value = directory.enabled;
      eligible.value = directory.eligible;
      if (!bots.value.some(bot => bot.id === account.value)) account.value = bots.value[0]?.id ?? null;
    }
    if (!enabled.value) {
      scan.value = undefined;
      return;
    }
    const { data } = await api.get<{ data: { items: Scan[] } }>(url, { signal });
    if (signal.aborted) return;
    const next = data.data.items.find(item => item.state === "queued") ?? data.data.items[0];
    if (next?.id !== scan.value?.id) {
      consent.value = false;
      idempotencyKey = "";
    }
    scan.value = next;
    statusReady.value = true;
    if (next?.state !== "completed" || next.found_count <= 0) return;
    try {
      const { data } = await api.get<{ data: Removal }>(removalURL(url, next.id), { signal });
      if (signal.aborted) return;
      removal.value = data.data;
      confirmationUnknown.value = false;
      clearRemovalPreview();
    } catch (cause) {
      if (!isAxiosError(cause) || cause.response?.status !== 404 ||
        cause.response.data?.code !== "DELETED_MEMBER_REMOVAL_NOT_FOUND") throw cause;
      if (signal.aborted) return;
      removal.value = undefined;
    }
    removalReady.value = true;
  });
}

async function start() {
  const accountID = account.value;
  if (!canStart.value || !accountID) return;
  await run("start", async (url, signal) => {
    const key = idempotencyKey ||= crypto.randomUUID();
    const { data } = await api.post<{ data: Scan }>(url, { account_id: accountID, consent: true }, {
      headers: { "Idempotency-Key": key }, signal,
    });
    if (signal.aborted) return;
    scan.value = data.data;
    consent.value = false;
    idempotencyKey = "";
  });
}

async function cancel() {
  const id = scan.value?.id;
  if (!id || !active.value) return;
  await run("cancel", async (url, signal) => {
    const itemURL = url + "/" + encodeURIComponent(id);
    await api.post(itemURL + "/cancel", undefined, { signal });
    const { data } = await api.get<{ data: Scan }>(itemURL, { signal });
    if (!signal.aborted) scan.value = data.data;
  });
}

function removalURL(url: string, scanID: string) {
  return url + "/" + encodeURIComponent(scanID) + "/removal";
}

async function prepareRemoval() {
  const id = scan.value?.id;
  if (!canPrepare.value || !id) return;
  await run("prepare", async (url, signal) => {
    const { data } = await api.post<{ data: RemovalPreview }>(removalURL(url, id) + "/prepare", undefined, { signal });
    if (!signal.aborted) preview.value = data.data;
  });
}

async function confirmRemoval() {
  const id = scan.value?.id;
  const ticket = preview.value?.ticket;
  if (!canConfirm.value || !id || !ticket) return;
  removalConsent.value = false;
  await run("confirm", async (url, signal) => {
    try {
      const { data } = await api.post<{ data: Removal }>(removalURL(url, id) + "/confirm", { ticket, confirm: true }, { signal });
      if (signal.aborted) return;
      removal.value = data.data;
      confirmationUnknown.value = false;
      clearRemovalPreview();
    } catch (cause) {
      if (signal.aborted) return;
      const status = isAxiosError(cause) ? cause.response?.status : undefined;
      removalReady.value = false;
      if (status && status >= 400 && status < 500) {
        clearRemovalPreview();
      } else {
        // A lost response may follow acceptance. Any explicit retry must use the same ticket.
        confirmationUnknown.value = true;
      }
      throw cause;
    }
  });
}

watch(account, () => {
  consent.value = false;
  idempotencyKey = "";
}, { flush: "sync" });

watch(() => scan.value?.id, () => {
  removal.value = undefined;
  removalReady.value = false;
  confirmationUnknown.value = false;
  clearRemovalPreview();
}, { flush: "sync" });

watch([() => props.base, () => props.https], (_, __, onCleanup) => {
  scan.value = undefined;
  statusReady.value = false;
  consent.value = false;
  operation.value = undefined;
  error.value = "";
  idempotencyKey = "";
  onCleanup(() => {
    request?.abort();
    clearRemovalPreview();
  });
  void refresh();
}, { immediate: true, flush: "sync" });
</script>
