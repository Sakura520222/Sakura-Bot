<template>
  <div class="communities-page">
    <header class="page-head">
      <div>
        <h2 class="page-title">社区与频道群组</h2>
        <p class="page-subtitle">
          统一管理机器人接入的频道与群组资产，集中处理监控配置、身份核验与已销号成员清理。
        </p>
      </div>
    </header>

    <n-tabs v-model:value="activeTab" type="line" animated @update:value="handleTabChange">
      <n-tab-pane name="channels" tab="监控频道">
        <ChannelsView />
      </n-tab-pane>
      <n-tab-pane name="bot-chats" tab="机器人所在群组与频道">
        <BotChatsView />
      </n-tab-pane>
    </n-tabs>
  </div>
</template>

<script setup lang="ts">
import { ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import ChannelsView from "./ChannelsView.vue";
import BotChatsView from "./BotChatsView.vue";

type CommunityTab = "channels" | "bot-chats";

const route = useRoute();
const router = useRouter();

function resolveTab(raw: unknown): CommunityTab {
  return raw === "bot-chats" ? "bot-chats" : "channels";
}

const activeTab = ref<CommunityTab>(resolveTab(route.query.tab));

watch(
  () => route.query.tab,
  (next) => {
    activeTab.value = resolveTab(next);
  },
);

function handleTabChange(next: string) {
  const tab = resolveTab(next);
  if (route.query.tab !== tab) {
    void router.replace({ path: "/communities", query: tab === "channels" ? {} : { tab } });
  }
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
  font-size: 20px;
  font-weight: 650;
  color: var(--sb-text);
  line-height: 1.3;
}

.page-subtitle {
  margin-top: 4px;
  font-size: 13px;
  color: var(--sb-text-2);
}
</style>
