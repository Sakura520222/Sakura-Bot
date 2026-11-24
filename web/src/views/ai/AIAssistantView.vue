<template>
  <div class="page">
    <header class="page-header">
      <div>
        <h2 class="page-title">智能助手配置</h2>
        <p class="page-subtitle">
          专注管理问答助手 Bot 的每日互动配额、群聊/评论区接入策略、签到积分与订阅门槛，与底层模型密钥解耦。
        </p>
      </div>
    </header>

    <div class="mt-md">
      <QAQuotaPanel />
      <QAAssistantPanel class="mt-md" />
    </div>
  </div>
</template>

<script setup lang="ts">
import QAQuotaPanel from "@/components/QAQuotaPanel.vue";
import QAAssistantPanel from "@/components/QAAssistantPanel.vue";
</script>

<style scoped>
.page-header {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
  flex-wrap: wrap;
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
  color: var(--sb-text-muted);
}
</style>
