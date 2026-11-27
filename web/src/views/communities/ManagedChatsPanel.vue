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

    <n-card v-else-if="communityID" class="asset-card" :bordered="true">
      <section class="managed-assets" :aria-label="t('onboarding.assets')">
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
          <n-select v-if="canBind && customBots.length" v-model:value="bindBotID" class="community-select"
            :disabled="!!operation || !!challenge" :aria-label="t('custom.bot_selector')" :options="botOptions" />
          <n-button
            v-if="canBind && !challenge"
            type="primary" round
            :disabled="loadingChats"
            :loading="operation === 'create'"
            @click="startBinding"
          >
            <template #icon><AddOutlined /></template>
            {{ t("onboarding.add") }}
          </n-button>
        </header>

        <n-alert v-if="challenge" type="info" :title="t('onboarding.connect')">
          <p class="connect-help">{{ t(bindBotID ? "custom.instructions" : "onboarding.instructions", { bot: selectedBotName }) }}</p>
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
          {{ t(customErrorText(bindingError), { bot: selectedBotName }) }}
          <template v-if="bindPermissions">
            <ul class="missing-rights">
              <li v-for="right in bindPermissions.missing" :key="right">{{ t(`onboarding.right.${right}`) }}</li>
            </ul>
            <n-button
              v-if="bindPermissions.grant_url" tag="a" :href="bindPermissions.grant_url"
              target="_blank" rel="noopener noreferrer" size="small" secondary
            >{{ t("onboarding.permissions.grant") }}</n-button>
          </template>
        </n-alert>
        <n-alert v-if="confirmed" type="success" role="status">
          {{ t("onboarding.success", { chat: confirmed }) }}
        </n-alert>
        <n-alert v-if="legacyAccess && monitorError" type="warning" role="status">
          {{ t("onboarding.monitor.load_error") }}
          <n-button size="small" class="retry" @click="loadMonitoring">{{ t("onboarding.retry") }}</n-button>
        </n-alert>

        <n-alert v-if="chatsError" type="error">
          {{ t("onboarding.error.load") }}
          <n-button size="small" class="retry" @click="reloadChats++">{{ t("onboarding.retry") }}</n-button>
        </n-alert>
        <n-skeleton v-else-if="loadingChats" text :repeat="3" />
        <n-empty v-else-if="!chats.length" :description="t('onboarding.no_assets')" :theme-overrides="emptyTheme" />
        <ul v-else class="chat-list" :aria-label="t('onboarding.assets')">
          <li v-for="{ chat, monitor, telegramURL } in assetRows" :key="chat.id" class="chat-row">
            <div class="chat-identity">
              <span class="chat-icon" aria-hidden="true">
                <ChannelOutlined v-if="chat.chat_type === 'channel'" />
                <SecurityOutlined v-else />
              </span>
              <div class="chat-details">
                <strong>{{ getChannelName(chat.telegram_chat_id, chat.username, chat.title) }}</strong>
              </div>
            </div>
            <div class="chat-badges">
              <n-tag size="small" round :bordered="false">{{ t(`onboarding.type.${chat.chat_type}`) }}</n-tag>
              <n-tag v-if="monitor" size="small" type="success" round :bordered="false">
                {{ t("onboarding.monitor.active") }}
              </n-tag>
            </div>
            <div class="chat-actions">
              <template v-if="legacyAccess">
                <template v-if="monitor">
                  <n-button
                    quaternary type="primary" size="small"
                    :loading="generating.has(monitor.url)"
                    @click="handleGenerate(monitor.url)"
                  >{{ t("onboarding.monitor.summary") }}</n-button>
                  <n-button quaternary size="small" @click="router.push({ name: 'Schedules', query: { channel: monitor.url } })">
                    {{ t("onboarding.monitor.schedule") }}
                  </n-button>
                  <n-button quaternary size="small" @click="router.push({ name: 'Interaction', query: { channel: monitor.url } })">
                    {{ t("onboarding.monitor.poll") }}
                  </n-button>
                </template>
                <n-button
                  v-else-if="chat.chat_type === 'channel' && monitoringLoaded"
                  quaternary type="primary" size="small"
                  :loading="adding.has(chat.id)"
                  @click="startMonitoring(chat)"
                >{{ t("onboarding.monitor.add") }}</n-button>
                <n-button
                  v-else-if="chat.chat_type !== 'channel'"
                  quaternary type="primary" size="small"
                  @click="router.push({ name: 'SecurityPolicies', query: { chat: String(chat.telegram_chat_id) } })"
                >{{ t("onboarding.monitor.guard") }}</n-button>
              </template>
              <n-button
                v-if="telegramURL"
                tag="a" :href="telegramURL"
                target="_blank" rel="noopener noreferrer" quaternary size="small"
              >{{ t("onboarding.open_telegram") }}</n-button>
              <n-button v-else quaternary size="small" @click="copyChatID(chat.telegram_chat_id)">
                {{ t("onboarding.monitor.copy_id") }}
              </n-button>
              <n-button
                v-if="canModerate && chat.chat_type !== 'channel'"
                quaternary size="small"
                @click="guardTarget = { community: communityID, id: chat.id, name: getChannelName(chat.telegram_chat_id, chat.username, chat.title) }"
              >Sakura Guard</n-button>
              <n-button v-if="assistantAvailable && canUseIndex && chat.chat_type !== 'channel'" quaternary size="small"
                @click="assistantGroup = chat">{{ t("assistant.title") }}</n-button>
              <template v-if="canBind">
                <n-button
                  v-if="canEditArchive && chat.chat_type === 'channel'"
                  quaternary size="small"
                  @click="archiveTarget = { community: communityID, id: chat.id, name: getChannelName(chat.telegram_chat_id, chat.username, chat.title) }"
                >{{ t("onboarding.archive.action") }}</n-button>
                <n-button quaternary size="small" @click="openPermissions(chat)">
                  {{ t("onboarding.permissions.action") }}
                </n-button>
                <n-popconfirm @positive-click="unbindChat(chat)">
                  <template #trigger>
                    <n-button quaternary type="error" size="small" :loading="removing.has(chat.id)">
                      {{ t("onboarding.unbind.action") }}
                    </n-button>
                  </template>
                  <span class="unbind-confirmation">
                    {{ t(chat.chat_type === "channel" ? "onboarding.archive.unbind" : "onboarding.unbind.confirm", {
                      chat: getChannelName(chat.telegram_chat_id, chat.username, chat.title),
                    }) }}
                  </span>
                </n-popconfirm>
              </template>
            </div>
          </li>
        </ul>
      </section>
    </n-card>
    <CommunityMediaPanel v-if="communityID && mediaAvailable" :key="communityID" :community="communityID"  :editable="canChangeMedia" :uploadable="businessPermissions.includes('community.media.upload')" />
  </n-spin>

  <n-modal v-model:show="showPermissions" preset="card" class="modal-responsive" :title="t('onboarding.permissions.action')">
    <div class="permissions-body" v-if="permissionTarget">
      <strong>{{ permissionTarget.name }}</strong>
      <n-skeleton v-if="permissionsLoading" text :repeat="3" />
      <n-alert v-else-if="permissionsError" type="error">{{ t("onboarding.permissions.load_error") }}</n-alert>
      <n-alert v-else-if="permissions?.missing.length" type="warning" :title="t('onboarding.permissions.missing')">
        <ul class="missing-rights">
          <li v-for="right in permissions.missing" :key="right">{{ t(`onboarding.right.${right}`) }}</li>
        </ul>
        <p>{{ t("onboarding.permissions.choose_chat", { chat: permissionTarget.name }) }}</p>
      </n-alert>
      <n-alert v-else-if="permissions" type="success">{{ t("onboarding.permissions.ready") }}</n-alert>
    </div>
    <template #footer>
      <div class="permissions-actions">
        <n-button :disabled="permissionsLoading" @click="loadPermissions">
          {{ t("onboarding.permissions.refresh") }}
        </n-button>
        <n-button v-if="permissions?.grant_url" type="primary" round tag="a" :href="permissions.grant_url"
          target="_blank" rel="noopener noreferrer"
        >{{ t("onboarding.permissions.grant") }}</n-button>
      </div>
    </template>
  </n-modal>
  <AssistantGroupDialog v-if="assistantGroup" :community="communityID" :group="assistantGroup" @close="assistantGroup = null" />
  <ManagedGuardDialog v-if="guardTarget" :community="guardTarget.community" :asset="guardTarget.id" :name="guardTarget.name"
    :can-configure="canEditArchive" @close="guardTarget = null" />
  <PrivateArchiveDialog
    v-if="archiveTarget"
    :community="archiveTarget.community"
    :asset="archiveTarget.id"
    :name="archiveTarget.name"
    :can-use-index="canUseIndex"
    @close="archiveTarget = null"
  />
</template>

<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import {useBusinessPermissions} from "@/api/business-roles";
import { computed, onMounted, ref, watch } from "vue";
import { useMessage } from "naive-ui";
import { useRouter } from "vue-router";
import { useAuthSession } from "@/api/auth";
import { addChannel, getChannels, type ChannelInfo } from "@/api/modules";
import { AddOutlined, ChannelOutlined, SecurityOutlined } from "@/components/icons";
import { useChannelSummary } from "@/composables/useChannelSummary";
import { channelMonitorReference, findMonitoredChannel } from "@/utils/monitoring-channels";
import {
  bindingErrorKey, bindingPermissions, createBindChallenge, getManagedChatPermissions,
  listCommunities, listManagedChats, removeManagedChat, verifyBindChallenge,
  type BindChallenge, type Community, type ManagedChat, type ManagedChatPermissions,
} from "../../api/onboarding";
import { useI18n } from "../../i18n";
import CommunityMediaPanel from "./CommunityMediaPanel.vue";
import PrivateArchiveDialog from "./PrivateArchiveDialog.vue";
import AssistantGroupDialog from "./AssistantGroupDialog.vue";
import ManagedGuardDialog from "./ManagedGuardDialog.vue";

const { t } = useI18n();
const { session } = useAuthSession();
const { generating, handleGenerate } = useChannelSummary();
const message = useMessage();
const router = useRouter();
const props = defineProps<{ legacyAccess?: boolean }>();
const emptyTheme = { textColor: "var(--sb-text-2)" };
const communities = ref<Community[]>([]);
const communityID = ref("");
const canBind = ref(false);
const bindBotID = ref("");
const customBots = ref<{id:string;username:string}[]>([]);
const selectedBotName = computed(() => "@" + (customBots.value.find(bot => bot.id === bindBotID.value)?.username ?? ""));
function customErrorText(key: string) {
  const customKeys: Record<string,string> = {
    "onboarding.error.pending": "custom.picker_pending",
    "onboarding.error.bot": "custom.picker_rights",
    "onboarding.error.unavailable": "custom.picker_unavailable",
  };
  return bindBotID.value ? (customKeys[key] ?? key) : key;
}
const botOptions = computed(() => [
  {value:"", label:t("custom.platform_bot")},
  ...customBots.value.map(bot => ({value:bot.id, label:"@" + bot.username})),
]);
const mediaAvailable = ref(false);
const businessPermissions=useBusinessPermissions(communityID);
const canChangeMedia = computed(() => session.value?.roles?.some(r => r === "tenant_owner" || r === "tenant_admin" || r === "operator" || r === "community_admin") === true
  || ["community_admin", "operator"].includes(communityRoles.value[communityID.value] ?? ""));
const communityRoles = ref<Record<string,string>>({});
const canEditArchive = computed(() => canUseIndex.value || communityRoles.value[communityID.value] === "community_admin");
const canUseIndex = computed(() => session.value?.roles?.some((role) => role === "tenant_owner" || role === "tenant_admin") === true);
const archiveTarget = ref<{ community: string; id: string; name: string } | null>(null);
const guardTarget = ref<{ community: string; id: string; name: string } | null>(null);
const guardAvailable = ref(false);
const assistantAvailable = ref(false);
const assistantGroup = ref<ManagedChat | null>(null);
const canModerate = computed(() => guardAvailable.value && (canEditArchive.value || communityRoles.value[communityID.value] === "moderator" || session.value?.roles?.includes("moderator")));
const loadingCommunities = ref(true);
const communityError = ref(false);
const chats = ref<ManagedChat[]>([]);
const loadingChats = ref(false);
const chatsError = ref(false);
const reloadChats = ref(0);
const challenge = ref<BindChallenge | null>(null);
const operation = ref<"create" | "verify" | null>(null);
const bindingError = ref("");
const bindPermissions = ref<ManagedChatPermissions | null>(null);
const confirmed = ref("");
const monitored = ref<ChannelInfo[]>([]);
const monitoringLoaded = ref(false);
const monitorError = ref(false);
const adding = ref(new Set<string>());
const removing = ref(new Set<string>());
const showPermissions = ref(false);
const permissionTarget = ref<{ community: string; id: string; name: string } | null>(null);
const permissions = ref<ManagedChatPermissions | null>(null);
const permissionsLoading = ref(false);
const permissionsError = ref(false);

const assetRows = computed(() => chats.value.map((chat) => ({
  chat,
  telegramURL: chat.username ? "https://t.me/" + encodeURIComponent(chat.username) : "",
  monitor: props.legacyAccess && chat.chat_type === "channel"
    ? findMonitoredChannel(monitored.value, { chatID: chat.telegram_chat_id, username: chat.username })
    : undefined,
})));

async function loadMonitoring() {
  monitorError.value = false;
  monitoringLoaded.value = false;
  try {
    const result = await getChannels();
    if (result.success) {
      monitored.value = result.data?.channels ?? [];
      monitoringLoaded.value = true;
    } else {
      monitorError.value = true;
    }
  } catch {
    monitorError.value = true;
  }
}

watch(() => props.legacyAccess, (enabled) => {
  if (enabled) void loadMonitoring();
}, { immediate: true });

async function startMonitoring(chat: ManagedChat) {
  if (adding.value.has(chat.id)) return;
  adding.value.add(chat.id);
  try {
    const result = await addChannel(channelMonitorReference({ chatID: chat.telegram_chat_id }));
    if (result.success) message.success(t("onboarding.monitor.added"));
    else message.error(result.message || t("onboarding.monitor.add_error"));
    await loadMonitoring();
  } catch {
    message.error(t("onboarding.monitor.add_error"));
  } finally {
    adding.value.delete(chat.id);
  }
}

async function copyChatID(id: number) {
  try {
    await navigator.clipboard.writeText(String(id));
    message.success(t("onboarding.monitor.copied"));
  } catch {
    message.error(t("onboarding.monitor.copy_error"));
  }
}

function openPermissions(chat: ManagedChat) {
  permissionTarget.value = { community: communityID.value, id: chat.id, name: getChannelName(chat.telegram_chat_id, chat.username, chat.title) };
  permissions.value = null;
  showPermissions.value = true;
  void loadPermissions();
}

async function loadPermissions() {
  const target = permissionTarget.value;
  if (!target) return;
  permissionsLoading.value = true;
  permissionsError.value = false;
  try {
    const result = await getManagedChatPermissions(target.community, target.id);
    if (permissionTarget.value === target) permissions.value = result;
  } catch {
    if (permissionTarget.value === target) {
      permissionsError.value = true;
      permissions.value = null;
    }
  } finally {
    if (permissionTarget.value === target) permissionsLoading.value = false;
  }
}

async function unbindChat(chat: ManagedChat) {
  if (removing.value.has(chat.id)) return;
  const community = communityID.value;
  removing.value.add(chat.id);
  try {
    await removeManagedChat(community, chat.id);
    if (communityID.value === community) {
      confirmed.value = "";
      chats.value = chats.value.filter((item) => item.id !== chat.id);
      reloadChats.value++;
    }
    message.success(t("onboarding.unbind.success"));
  } catch {
    message.error(t("onboarding.unbind.error"));
  } finally {
    removing.value.delete(chat.id);
  }
}

async function loadCommunities() {
  loadingCommunities.value = true;
  communityError.value = false;
  try {
    const result = await listCommunities();
    communities.value = result.items;
    communityID.value = result.items[0]?.id ?? "";
    canBind.value = result.can_bind_chats;
    customBots.value = result.custom_bots ?? [];
    communityRoles.value = result.community_roles ?? {};
    guardAvailable.value = result.managed_guard_available === true;
    assistantAvailable.value = result.hosted_assistant_available === true;
    mediaAvailable.value = result.media_available === true;
  } catch {
    communityError.value = true;
  } finally {
    loadingCommunities.value = false;
  }
}

function resetBinding() {
  challenge.value = null;
  bindingError.value = "";
  bindPermissions.value = null;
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
    challenge.value = await createBindChallenge(communityID.value, bindBotID.value);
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
  bindPermissions.value = null;
  try {
    const chat = await verifyBindChallenge(communityID.value, challenge.value.token, bindBotID.value);
    challenge.value = null;
    confirmed.value = getChannelName(chat.telegram_chat_id, chat.username, chat.title);
    reloadChats.value++;
  } catch (error) {
    bindingError.value = bindingErrorKey(error);
    bindPermissions.value = bindingPermissions(error);
    if (bindingError.value === "onboarding.error.expired") challenge.value = null;
  } finally {
    operation.value = null;
  }
}

onMounted(loadCommunities);
</script>

<style scoped>
.permissions-body {
  display: grid;
  gap: 12px;
}
.permissions-actions {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-end;
  gap: 8px;
}
.missing-rights {
  margin: 6px 0 10px;
  padding-inline-start: 20px;
  list-style: disc;
}
.unbind-confirmation {
  display: block;
  max-width: min(300px, calc(100vw - 72px));
}
.asset-card {
  container: managed-chats / inline-size;
}
.asset-card :deep(.n-card__content) {
  min-width: 0;
  padding: clamp(14px, 2.7vw, 24px);
}
.managed-assets {
  display: grid;
  gap: 16px;
}
.asset-header {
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
  border-top: 1px solid var(--sb-border);
}
.chat-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto auto;
  align-items: center;
  gap: 12px;
  padding: 14px 0;
}
.chat-row + .chat-row {
  border-top: 1px solid var(--sb-border);
}
.chat-identity,
.chat-badges,
.chat-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}
.chat-badges,
.chat-actions {
  flex-wrap: wrap;
}
.chat-actions {
  justify-content: flex-end;
  gap: 4px;
}
.chat-icon {
  display: grid;
  flex: none;
  place-items: center;
  width: 38px;
  height: 38px;
  border-radius: var(--sb-radius);
  background: var(--sb-accent-soft);
  color: var(--sb-accent);
  font-size: 18px;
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
@container managed-chats (max-width: 800px) {
  .chat-row {
    grid-template-columns: minmax(0, 1fr) auto;
  }
  .chat-actions {
    grid-column: 1 / -1;
    justify-content: flex-start;
  }
}
</style>
