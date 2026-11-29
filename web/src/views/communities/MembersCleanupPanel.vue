<template>
  <n-card class="mt-md">
    <n-alert v-if="!legacyAccess" type="info">{{ t("members.cleanup_unavailable") }}</n-alert>
    <template v-else>
      <n-space>
        <n-button type="primary" :disabled="loading || failed" @click="open">{{ t("members.cleanup") }}</n-button>
        <n-button :loading="loading" @click="load(true)">{{ t("mguard.reload") }}</n-button>
      </n-space>
      <n-alert v-if="failed" type="error" class="mt-md">{{ t("members.load_failed") }}</n-alert>
      <DeletedUsersCleanupPanel
        ref="panel" :groups="groups" :blocked="blocked || loading || failed" @changed="load()"
      />
    </template>
  </n-card>
</template>

<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { useAuthSession } from "@/api/auth";
import { getGuardBotChats, type BotChat } from "@/api/guard";
import { useI18n } from "@/i18n";
import DeletedUsersCleanupPanel from "@/components/DeletedUsersCleanupPanel.vue";

const route = useRoute();
const { session } = useAuthSession();
const { t } = useI18n();
const legacyAccess = computed(() => session.value?.legacy_admin_access === true);
const panel = ref<InstanceType<typeof DeletedUsersCleanupPanel> | null>(null);
const groups = ref<BotChat[]>([]);
const loading = ref(false);
const failed = ref(false);
const blocked = ref(false);
let request: AbortController | undefined;
let timer: ReturnType<typeof setTimeout> | undefined;

function cancelLoad() {
  request?.abort();
  if (timer !== undefined) clearTimeout(timer);
}

async function load(refresh = false) {
  cancelLoad();
  if (!legacyAccess.value) return;
  const controller = new AbortController();
  request = controller;
  loading.value = true;
  failed.value = false;
  try {
    const data = await getGuardBotChats(refresh, controller.signal);
    if (controller.signal.aborted) return;
    blocked.value = data.discovering || data.cleanup?.status === "running" || data.history_cleanup?.status === "running";
    groups.value = data.chats.filter(chat =>
      chat.joined === true && chat.is_admin === true && chat.identity_verified && chat.is_standalone &&
      !chat.error && (chat.chat_type === "group" || chat.chat_type === "supergroup"),
    );
    if (blocked.value) timer = setTimeout(() => void load(), 2000);
  } catch {
    if (!controller.signal.aborted) failed.value = true;
  } finally {
    if (!controller.signal.aborted) loading.value = false;
  }
}

function open() {
  const requested = typeof route.query.chat === "string" ? route.query.chat : "";
  if (!requested) {
    panel.value?.open();
    return;
  }
  const chatID = Number(requested);
  if (Number.isSafeInteger(chatID) && chatID < 0) panel.value?.open(chatID);
}

watch([legacyAccess, () => session.value?.tenant_id], () => {
  groups.value = [];
  loading.value = false;
  void load();
}, { immediate: true });
onUnmounted(cancelLoad);
</script>
