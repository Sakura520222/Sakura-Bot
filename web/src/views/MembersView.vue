<template>
  <div class="page">
    <header class="page-header"><h2 class="page-title">{{ t("members.title") }}</h2></header>
    <n-tabs type="line" :value="tab" @update:value="selectTab">
      <n-tab name="lookup">{{ t("members.lookup") }}</n-tab>
      <n-tab name="lists">{{ t("guardlist.title") }}</n-tab>
      <n-tab name="appeals">{{ t("members.appeal.title") }}</n-tab>
      <n-tab name="cleanup">
        {{ t(managedCleanupAccess && !session?.legacy_admin_access ? "members.cleanup_scan.title" : "members.cleanup") }}
      </n-tab>
    </n-tabs>

    <n-card v-if="showDirectory" class="mt-md">
      <n-space>
        <n-select
          v-model:value="community" :options="communityOptions" :loading="loadingCommunities"
          :placeholder="t('members.select_community')" :aria-label="t('members.select_community')" filterable
          style="width: min(16rem, 74vw)"
        />
        <n-select
          v-model:value="asset" :options="groupOptions" :loading="loadingGroups"
          :placeholder="t('members.select_group')" :aria-label="t('members.select_group')" filterable
          style="width: min(21rem, 74vw)"
        />
      </n-space>
      <n-alert v-if="directoryError" type="error" class="mt-md">
        {{ t("members.load_failed") }}
        <n-button text @click="loadCommunities">{{ t("mguard.reload") }}</n-button>
      </n-alert>
      <n-empty v-else-if="!loadingCommunities && !loadingGroups && !asset" class="mt-md" :description="t('members.no_groups')" />
      <template v-else-if="base">
        <ManagedDeletedMemberScanPanel v-if="tab === 'cleanup'" :key="cleanupScope"
          :base="base" :https="session?.https === true" />
        <ManagedGuardSubjects v-else-if="tab === 'lists'" :key="base" :base="base" :refresh-key="0" />
        <MemberAppealsPanel v-else-if="tab === 'appeals'" :key="base" :base="base" />
        <template v-else>
          <form class="mt-md" @submit.prevent="lookup">
            <n-form-item :label="queryLabel" label-placement="top">
              <n-space>
                <n-input v-model:value="query" :maxlength="searchByName ? 128 : 19"
                  :input-props="{ inputmode: searchByName ? 'text' : 'numeric', 'aria-label': queryLabel }" />
                <n-button attr-type="submit" type="primary" :loading="querying" :disabled="!validQuery">{{ t("members.lookup") }}</n-button>
              </n-space>
            </n-form-item>
          </form>
          <n-alert v-if="queryError" type="error">{{ t(queryError) }}</n-alert>
          <n-list v-else-if="results?.length">
            <n-list-item v-for="member in results" :key="member.id">
              <n-descriptions :column="1" label-placement="left">
                <n-descriptions-item v-if="member.name || member.username" :label="t('members.profile')">
                  {{ getChannelName(member.id, member.username, member.name) }}
                </n-descriptions-item>
                <n-descriptions-item :label="t('members.user_id')">{{ member.id }}</n-descriptions-item>
                <n-descriptions-item :label="t('members.status')">{{ t('members.state.' + member.status) }}</n-descriptions-item>
              </n-descriptions>
            </n-list-item>
          </n-list>
          <n-empty v-else-if="results" :description="t('members.no_results')" />
        </template>
      </template>
    </n-card>
    <MembersCleanupPanel v-if="tab === 'cleanup' && (!managedCleanupAccess || session?.legacy_admin_access)" />
  </div>
</template>

<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { isAxiosError } from "axios";
import { useAuthSession } from "@/api/auth";
import api from "@/api/client";
import { listCommunities, listManagedChats, type Community, type ManagedChat } from "@/api/onboarding";
import { useI18n } from "@/i18n";
import { getChannelName } from "@/utils/formatters";
import ManagedGuardSubjects from "./communities/ManagedGuardSubjects.vue";
import ManagedDeletedMemberScanPanel from "./communities/ManagedDeletedMemberScanPanel.vue";
import MembersCleanupPanel from "./communities/MembersCleanupPanel.vue";
import MemberAppealsPanel from "./communities/MemberAppealsPanel.vue";

type MemberStatus = "creator" | "administrator" | "member" | "restricted" | "left" | "kicked";
interface Member { id: string; status: MemberStatus; name?: string; username?: string }

const { t } = useI18n();
const { session } = useAuthSession();
const route = useRoute();
const router = useRouter();
const tab = computed(() => {
  const name = route.query.tab;
  return name === "lists" || name === "appeals" || name === "cleanup" ? name : "lookup";
});
const managedCleanupAccess = computed(() => {
  const current = session.value;
  return Boolean(current?.authenticated && current.deploy_mode === "saas" && current.csrf_token &&
    current.tenant_id && current.user_id && current.roles?.some(role => role === "tenant_owner" || role === "tenant_admin"));
});
const showDirectory = computed(() => tab.value !== "cleanup" || managedCleanupAccess.value);
const cleanupScope = computed(() => JSON.stringify([session.value?.tenant_id, session.value?.user_id]));
function selectTab(value: string) {
  void router.replace({ query: value === "lookup" ? {} : { tab: value } });
}

const communities = ref<Community[]>([]);
const groups = ref<ManagedChat[]>([]);
const community = ref<string | null>(null);
const asset = ref<string | null>(null);
const loadingCommunities = ref(false);
const loadingGroups = ref(false);
const directoryError = ref(false);
const communityOptions = computed(() => communities.value.map(item => ({ value: item.id, label: item.name })));
const groupOptions = computed(() => groups.value.map(item => ({
  value: item.id, label: getChannelName(item.telegram_chat_id, item.username, item.title),
})));
const base = computed(() => community.value && asset.value
  ? "/v1/communities/" + encodeURIComponent(community.value) + "/managed-chats/" + encodeURIComponent(asset.value) + "/guard" : "");

let directoryRevision = 0;
let groupRequest: AbortController | undefined;
async function loadCommunities() {
  const revision = ++directoryRevision;
  loadingCommunities.value = true;
  directoryError.value = false;
  try {
    const data = await listCommunities();
    if (revision !== directoryRevision) return;
    communities.value = data.items;
    const next = data.items.some(c => c.id === community.value) ? community.value : data.items[0]?.id ?? null;
    if (community.value === next) void loadGroups(next);
    else community.value = next;
  } catch {
    if (revision === directoryRevision) directoryError.value = true;
  } finally {
    if (revision === directoryRevision) loadingCommunities.value = false;
  }
}

async function loadGroups(id: string | null) {
  groupRequest?.abort();
  asset.value = null;
  groups.value = [];
  loadingGroups.value = Boolean(id);
  if (!id) return;
  const controller = new AbortController();
  groupRequest = controller;
  directoryError.value = false;
  try {
    const chats = await listManagedChats(id, controller.signal);
    if (controller.signal.aborted) return;
    groups.value = chats.filter(chat => chat.enabled !== false && (chat.chat_type === "group" || chat.chat_type === "supergroup"));
    asset.value = groups.value[0]?.id ?? null;
  } catch {
    if (!controller.signal.aborted) directoryError.value = true;
  } finally {
    if (!controller.signal.aborted) loadingGroups.value = false;
  }
}

const query = ref("");
const searchByName = computed(() => session.value?.legacy_admin_access === true);
const queryLabel = computed(() => t(searchByName.value ? "members.search_query" : "members.user_id"));
const validID = computed(() => /^[1-9]\d{0,18}$/.test(query.value.trim()));
const validQuery = computed(() => validID.value ||
  searchByName.value && !/^\d+$/.test(query.value.trim()) && Boolean(query.value.trim().replace(/^@\s*/, "")));
const querying = ref(false);
const results = ref<Member[] | null>(null);
const queryError = ref("");
let memberRequest: AbortController | undefined;
function clearLookup() {
  memberRequest?.abort();
  querying.value = false;
  queryError.value = "";
  results.value = null;
}
async function lookup() {
  if (!base.value || !validQuery.value || querying.value) return;
  clearLookup();
  const controller = new AbortController();
  memberRequest = controller;
  querying.value = true;
  try {
    const term = query.value.trim();
    const path = base.value + "/members";
    if (validID.value) {
      const { data } = await api.get<{ data: Member }>(path + "/" + term, { signal: controller.signal });
      if (!controller.signal.aborted) results.value = [data.data];
    } else {
      const { data } = await api.get<{ data: { items: Member[] } }>(path, { params: { query: term }, signal: controller.signal });
      if (!controller.signal.aborted) results.value = data.data.items;
    }
  } catch (err) {
    if (controller.signal.aborted) return;
    const code = isAxiosError(err) ? err.response?.data?.code : "";
    queryError.value = code === "FORBIDDEN" ? "members.forbidden"
      : code === "MEMBER_BOT_ADMIN_REQUIRED" ? "members.bot_admin_required"
      : code === "MEMBER_SEARCH_CONNECTION_REQUIRED" ? "members.search_connection_required"
      : code === "INVALID_MEMBER_ID" ? "members.invalid_id" : "members.lookup_failed";
  } finally {
    if (!controller.signal.aborted) querying.value = false;
  }
}

watch(community, loadGroups, { flush: "sync" });
watch([base, query, tab], clearLookup, { flush: "sync" });
watch([cleanupScope, () => session.value?.authenticated], () => {
  ++directoryRevision;
  groupRequest?.abort();
  clearLookup();
  communities.value = [];
  community.value = null;
  asset.value = null;
  loadingCommunities.value = false;
  directoryError.value = false;
  if (showDirectory.value) void loadCommunities();
}, { immediate: true, flush: "sync" });
watch(showDirectory, visible => {
  if (visible && !communities.value.length && !loadingCommunities.value) void loadCommunities();
});
onUnmounted(() => {
  ++directoryRevision;
  groupRequest?.abort();
  memberRequest?.abort();
});
</script>
