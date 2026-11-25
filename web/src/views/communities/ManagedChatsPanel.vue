<template>
  <n-spin :show="loadingCommunities">
    <n-alert v-if="communityError" type="error">
      {{ t("onboarding.error.load") }}
      <n-button size="small" class="retry" @click="loadCommunities">{{ t("onboarding.retry") }}</n-button>
    </n-alert>
    <n-empty
      v-else-if="!loadingCommunities && !communities.length"
      :description="t('onboarding.no_community')"
      :theme-overrides="emptyTheme"
    />

    <section v-else-if="communityID" class="managed-assets" :aria-label="t('onboarding.assets')">
      <header class="asset-header">
        <n-select
          v-if="communities.length > 1"
          v-model:value="communityID"
          class="community-select"
          :aria-label="t('onboarding.community')"
          :options="communities.map(({ id, name }) => ({ value: id, label: name }))"
          :disabled="!!operation"
        />
        <h3 v-else class="community-name">{{ communities[0]?.name }}</h3>
        <n-button
          v-if="canBind && !challenge"
          type="primary"
          :disabled="loadingChats"
          :loading="operation === 'create'"
          @click="startBinding"
        >{{ t("onboarding.add") }}</n-button>
      </header>

      <n-alert v-if="challenge" type="info" :title="t('onboarding.connect')">
        <p class="connect-help">{{ t("onboarding.instructions") }}</p>
        <div class="connect-actions">
          <n-button
            tag="a"
            :href="challenge.deep_link"
            target="_blank"
            rel="noopener noreferrer"
          >{{ t("onboarding.open_telegram") }}</n-button>
          <n-button
            type="primary"
            :loading="operation === 'verify'"
            @click="confirmBinding"
          >{{ t("onboarding.verify") }}</n-button>
          <n-button text :disabled="!!operation" @click="resetBinding">{{ t("onboarding.close") }}</n-button>
        </div>
      </n-alert>
      <n-alert v-if="bindingError" :type="bindingError === 'onboarding.error.pending' ? 'info' : 'error'" role="status">
        {{ t(bindingError) }}
      </n-alert>
      <n-alert v-if="confirmed" type="success" role="status">
        {{ t("onboarding.success", { chat: confirmed }) }}
      </n-alert>

      <n-alert v-if="chatsError" type="error">
        {{ t("onboarding.error.load") }}
        <n-button size="small" class="retry" @click="reloadChats++">{{ t("onboarding.retry") }}</n-button>
      </n-alert>
      <n-skeleton v-else-if="loadingChats" text :repeat="3" />
      <n-empty v-else-if="!chats.length" :description="t('onboarding.no_assets')" :theme-overrides="emptyTheme" />
      <ul v-else class="chat-list">
        <li v-for="chat in chats" :key="chat.id" class="chat-row">
          <div class="chat-details">
            <strong>{{ chat.title || chat.telegram_chat_id }}</strong>
            <span>{{ chat.username ? "@" + chat.username : chat.telegram_chat_id }}</span>
          </div>
          <n-tag size="small" :bordered="false">{{ t(`onboarding.type.${chat.chat_type}`) }}</n-tag>
        </li>
      </ul>
    </section>
  </n-spin>
</template>

<script setup lang="ts">
import { onMounted, ref, watch } from "vue";
import {
  bindingErrorKey, createBindChallenge, listCommunities, listManagedChats, verifyBindChallenge,
  type BindChallenge, type Community, type ManagedChat,
} from "../../api/onboarding";
import { useI18n } from "../../i18n";

const { t } = useI18n();
const emptyTheme = { textColor: "var(--sb-text-2)" };
const communities = ref<Community[]>([]);
const communityID = ref("");
const canBind = ref(false);
const loadingCommunities = ref(true);
const communityError = ref(false);
const chats = ref<ManagedChat[]>([]);
const loadingChats = ref(false);
const chatsError = ref(false);
const reloadChats = ref(0);
const challenge = ref<BindChallenge | null>(null);
const operation = ref<"create" | "verify" | null>(null);
const bindingError = ref("");
const confirmed = ref("");

async function loadCommunities() {
  loadingCommunities.value = true;
  communityError.value = false;
  try {
    const result = await listCommunities();
    communities.value = result.items;
    communityID.value = result.items[0]?.id ?? "";
    canBind.value = result.can_bind_chats;
  } catch {
    communityError.value = true;
  } finally {
    loadingCommunities.value = false;
  }
}

function resetBinding() {
  challenge.value = null;
  bindingError.value = "";
  confirmed.value = "";
}

watch(communityID, resetBinding);
watch([communityID, reloadChats], async ([id], _, onCleanup) => {
  if (!id) return;
  const controller = new AbortController();
  onCleanup(() => controller.abort());
  loadingChats.value = true;
  chatsError.value = false;
  try {
    const items = await listManagedChats(id, controller.signal);
    if (!controller.signal.aborted) chats.value = items;
  } catch {
    if (!controller.signal.aborted) chatsError.value = true;
  } finally {
    if (!controller.signal.aborted) loadingChats.value = false;
  }
});

async function startBinding() {
  resetBinding();
  operation.value = "create";
  try {
    challenge.value = await createBindChallenge(communityID.value);
  } catch (error) {
    bindingError.value = bindingErrorKey(error);
  } finally {
    operation.value = null;
  }
}

async function confirmBinding() {
  if (!challenge.value || operation.value) return;
  operation.value = "verify";
  bindingError.value = "";
  try {
    const chat = await verifyBindChallenge(communityID.value, challenge.value.token);
    challenge.value = null;
    confirmed.value = chat.title || String(chat.telegram_chat_id);
    reloadChats.value++;
  } catch (error) {
    bindingError.value = bindingErrorKey(error);
    if (bindingError.value === "onboarding.error.expired") challenge.value = null;
  } finally {
    operation.value = null;
  }
}

onMounted(loadCommunities);
</script>

<style scoped>
.managed-assets {
  display: grid;
  gap: 16px;
}
.asset-header,
.chat-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.asset-header,
.connect-actions {
  flex-wrap: wrap;
}
.community-name {
  margin: 0;
  min-width: 0;
  font-size: 16px;
  overflow-wrap: anywhere;
}
.community-select {
  width: min(100%, 240px);
}
.connect-help {
  margin: 0 0 12px;
}
.connect-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}
.retry {
  margin-inline-start: 8px;
}
.chat-list {
  margin: 0;
  padding: 0;
  list-style: none;
}
.chat-row {
  padding: 12px 0;
  border-bottom: 1px solid var(--sb-border);
}
.chat-details {
  display: grid;
  gap: 2px;
  min-width: 0;
  overflow-wrap: anywhere;
}
.chat-details span {
  color: var(--sb-text-2);
  font-size: 13px;
  font-variant-numeric: tabular-nums;
}
</style>
