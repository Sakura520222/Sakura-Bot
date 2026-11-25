<template>
  <div class="communities-page">
    <header class="page-head">
      <div>
        <h2 class="page-title">{{ t("onboarding.page") }}</h2>
      </div>
    </header>

    <n-tabs v-if="legacyAccess" :value="activeTab" type="line" animated @update:value="handleTabChange">
      <n-tab-pane name="managed" :tab="t('onboarding.assets')">
        <ManagedChatsPanel :legacy-access="legacyAccess" />
      </n-tab-pane>
      <n-tab-pane name="channels" tab="监控频道">
        <ChannelsView embedded />
      </n-tab-pane>
      <n-tab-pane name="bot-chats" tab="机器人所在群组与频道">
        <BotChatsView />
      </n-tab-pane>
    </n-tabs>
    <ManagedChatsPanel v-else />
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useAuthSession } from "../api/auth";
import { useI18n } from "../i18n";
import ChannelsView from "./ChannelsView.vue";
import BotChatsView from "./BotChatsView.vue";
import ManagedChatsPanel from "./communities/ManagedChatsPanel.vue";

const route = useRoute();
const router = useRouter();
const { session } = useAuthSession();
const { t } = useI18n();
const legacyAccess = computed(() => session.value?.legacy_admin_access === true);
const activeTab = computed(() => {
  const tab = route.query.tab;
  return tab === "managed" || tab === "bot-chats" ? tab : "channels";
});

function handleTabChange(tab: string) {
  void router.replace({ path: "/communities", query: tab === "channels" ? {} : { tab } });
}
</script>

<style scoped>
.communities-page {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.page-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
}

.page-title {
  font-size: clamp(24px, 2.5vw, 30px);
  font-weight: 650;
  color: var(--sb-text);
  line-height: 1.3;
}
</style>
