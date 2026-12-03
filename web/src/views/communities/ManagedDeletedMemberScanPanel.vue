<template>
  <n-space vertical class="mt-md">
    <n-alert v-if="!https" type="info">{{ t("members.cleanup_scan.https_required") }}</n-alert>
    <template v-else>
      <n-alert v-if="error || availabilityNotice" :type="error ? 'error' : 'info'">
        {{ t(error || availabilityNotice) }}
      </n-alert>
      <n-select v-if="accountOptions.length" v-model:value="account" :options="accountOptions"
        :placeholder="t('members.cleanup_scan.account')" :aria-label="t('members.cleanup_scan.account')"
        :disabled="Boolean(operation) || active" style="width: min(21rem, 74vw)" />
      <n-checkbox v-if="account && !active && !availabilityNotice" v-model:checked="consent" :disabled="Boolean(operation)">
        {{ t("members.cleanup_scan.consent") }}
      </n-checkbox>
      <n-space align="center">
        <n-button v-if="accountOptions.length && !active" type="primary" :loading="operation === 'start'"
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
  state: "queued" | "completed" | "cancelled" | "failed";
  seen_count: number;
  found_count: number;
  last_error?: string;
};
type Operation = "refresh" | "start" | "cancel";

const props = defineProps<{ base: string; https: boolean }>();
const { t } = useI18n();
const scan = ref<Scan>();
const account = ref<string | null>(null);
const consent = ref(false);
const bots = ref<HostedBot[]>([]);
const enabled = ref<boolean>();
const eligible = ref(false);
const statusReady = ref(false);
const operation = ref<Operation>();
const error = ref("");
const active = computed(() => scan.value?.state === "queued");
const accountOptions = computed(() => bots.value.map(bot => ({ value: bot.id, label: bot.telegram_id || bot.id })));
const availabilityNotice = computed(() => {
  if (enabled.value === undefined) return "";
  if (!enabled.value) return "members.cleanup_scan.disabled";
  if (!eligible.value) return "members.cleanup_scan.plan_limit";
  if (!bots.value.length) return "members.cleanup_scan.no_account";
  return "";
});
const canStart = computed(() => props.https && !operation.value && !active.value && consent.value &&
  enabled.value === true && eligible.value && statusReady.value && bots.value.some(bot => bot.id === account.value));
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

async function run(kind: Operation, action: (url: string, signal: AbortSignal) => Promise<void>) {
  if (operation.value || !props.https) return;
  const controller = new AbortController();
  request = controller;
  operation.value = kind;
  error.value = "";
  try {
    await action(props.base + "/deleted-member-scans", controller.signal);
  } catch (cause) {
    if (controller.signal.aborted) return;
    const code = isAxiosError(cause) ? cause.response?.data?.code : "";
    switch (code) {
      case "DELETED_MEMBER_SCAN_DISABLED": error.value = "members.cleanup_scan.disabled"; break;
      case "DELETED_MEMBER_SCAN_CONFLICT":
      case "DELETED_MEMBER_SCAN_NOT_FOUND": error.value = "members.cleanup_scan.access_changed"; break;
      case "FORBIDDEN":
      case "TELEGRAM_ADMIN_REQUIRED": error.value = "members.forbidden"; break;
      case "MEMBER_BOT_ADMIN_REQUIRED": error.value = "members.bot_admin_required"; break;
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

watch(account, () => {
  consent.value = false;
  idempotencyKey = "";
}, { flush: "sync" });

watch([() => props.base, () => props.https], (_, __, onCleanup) => {
  scan.value = undefined;
  statusReady.value = false;
  consent.value = false;
  operation.value = undefined;
  error.value = "";
  idempotencyKey = "";
  onCleanup(() => request?.abort());
  void refresh();
}, { immediate: true, flush: "sync" });
</script>
