<template>
  <n-modal
    :show="true"
    preset="card"
    class="modal-responsive"
    :title="t('onboarding.archive.action')"
    :closable="!saving"
    :close-on-esc="!saving"
    :mask-closable="!saving"
    @update:show="close"
  >
    <div class="archive-body">
      <strong>{{ name }}</strong>
      <n-skeleton v-if="loading" text :repeat="3" />
      <div v-else-if="state" class="archive-setting">
        <div>
          <span class="archive-label">{{ t("onboarding.archive.toggle") }}</span>
          <p>{{ t("onboarding.archive.hint") }}</p>
          <p v-if="archiveStart">{{ t("onboarding.archive.live_since", { time: archiveStart }) }}</p>
          <router-link v-if="canOpenHistory" :to="{ name: 'UserBot', query: { history_community: community, history_asset: asset } }">
            {{ t("onboarding.archive.history_link") }}
          </router-link>
        </div>
        <n-switch
          :value="state.enabled"
          :loading="saving"
          :aria-label="t('onboarding.archive.toggle')"
          @update:value="save"
        />
      </div>
      <archive-index-panel v-if="state && canUseIndex" :community="community" :asset="asset" />
      <n-collapse v-if="session?.deploy_mode === 'saas' && session?.csrf_token">
        <n-collapse-item :title="t('channelIndex.title')" name="channel-index" display-directive="if">
          <ChannelIndexPanel :community="community" :asset="asset" :history-available="session?.https === true" />
        </n-collapse-item>
      </n-collapse>
      <n-collapse v-if="state?.enabled">
        <n-collapse-item :title="t('channelAi.title')" name="channel-ai">
          <ChannelAIPanel :community="community" :asset="asset" />
        </n-collapse-item>
      </n-collapse>
      <n-collapse v-if="state && canUseIndex">
        <n-collapse-item name="share" :title="t('shared.consent')"><ChannelSharingPanel :community="community" :asset="asset" :archived="state.enabled" /></n-collapse-item>
      </n-collapse>
      <n-alert v-if="error" type="error" role="status">
        {{ t(error) }}
      </n-alert>
    </div>
    <template #footer>
      <div class="archive-actions">
        <n-button v-if="!state && error" :loading="loading" @click="load">{{ t("onboarding.retry") }}</n-button>
        <n-button type="primary" round :disabled="saving" @click="close()">{{ t("onboarding.close") }}</n-button>
      </div>
    </template>
  </n-modal>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from "vue";
import { useAuthSession } from "@/api/auth";
import { getKnowledgeArchive, saveKnowledgeArchive, type KnowledgeArchiveState } from "@/api/onboarding";
import { useI18n } from "@/i18n";
import ArchiveIndexPanel from "./ArchiveIndexPanel.vue";
import ChannelIndexPanel from "./ChannelIndexPanel.vue";
import ChannelAIPanel from "./ChannelAIPanel.vue";
import ChannelSharingPanel from "./ChannelSharingPanel.vue";

const props = defineProps<{ community: string; asset: string; name: string; canUseIndex: boolean }>();
const emit = defineEmits<{ close: [] }>();
const { t, locale } = useI18n();
const { session } = useAuthSession();
const state = ref<KnowledgeArchiveState | null>(null);
const archiveStart = computed(() => {
  if (!state.value?.enabled || state.value.enabled_since <= 0) return "";
  return new Date(state.value.enabled_since * 1000).toLocaleString(locale.value, { dateStyle: "medium", timeStyle: "short" });
});
const canOpenHistory = computed(() => {
  const auth = session.value;
  return state.value?.enabled === true && auth?.deploy_mode === "saas" && auth.https && !!auth.csrf_token
    && auth.roles?.some(role => role === "tenant_owner" || role === "tenant_admin") === true;
});
const loading = ref(false);
const saving = ref(false);
const error = ref("");
const controller = new AbortController();

function close(show?: boolean) {
  if (show !== true && !saving.value) emit("close");
}

async function load() {
  loading.value = true;
  error.value = "";
  try {
    state.value = await getKnowledgeArchive(props.community, props.asset, controller.signal);
  } catch {
    if (!controller.signal.aborted) error.value = "onboarding.archive.load_error";
  } finally {
    loading.value = false;
  }
}

async function save(enabled: boolean) {
  if (saving.value) return;
  saving.value = true;
  error.value = "";
  try {
    state.value = await saveKnowledgeArchive(props.community, props.asset, enabled);
  } catch {
    error.value = "onboarding.archive.save_error";
  } finally {
    saving.value = false;
  }
}

onMounted(load);
onUnmounted(() => controller.abort());
</script>

<style scoped>
.archive-body {
  display: grid;
  gap: 14px;
}
.archive-setting {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
  padding: 12px 0 0;
  border-top: 1px solid var(--sb-border);
}
.archive-label {
  font-weight: 650;
}
.archive-setting p {
  margin: 4px 0 0;
  color: var(--sb-text-2);
}
.archive-actions {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-end;
  gap: 8px;
}
</style>
