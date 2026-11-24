<template>
  <div class="page">
    <!-- 统一页头：标题 + 一句话用途 + 唯一主操作（RFC §11.2：消除旧版默认模型双套保存按钮） -->
    <header class="page-header">
      <div>
        <h2 class="page-title">模型与助手配置</h2>
        <p class="page-subtitle">统一管理 AI 厂商、模型用途绑定、提示词模板及智能助手运营设置。</p>
      </div>
      <n-button
        type="primary"
        :loading="profilesPanel?.saving"
        :disabled="!profilesPanel || profilesPanel.busy || !profilesPanel.dirty"
        @click="profilesPanel?.save()"
      >
        保存厂商、模型与用途
      </n-button>
    </header>

    <!-- 首屏三态之 loading：骨架占位 -->
    <template v-if="firstLoading">
      <n-card class="mt-md"><n-skeleton text :repeat="6" /></n-card>
      <n-card class="mt-md"><n-skeleton text :repeat="6" /></n-card>
    </template>

    <!-- 首屏三态之 error：给出原因与重试入口，禁止白屏 -->
    <n-card v-else-if="loadError" class="mt-md">
      <n-result status="error" title="配置加载失败" :description="loadError">
        <template #footer>
          <n-button type="primary" @click="loadData()">重新加载</n-button>
        </template>
      </n-result>
    </n-card>

    <template v-else>
      <!-- 分区一：统一厂商、模型池与用途绑定（唯一模型配置真相源） -->
      <AIProfilesPanel ref="profilesPanel" class="mt-md" />

      <!-- 分区二：提示词管理（页签切换 + 编辑 + 恢复默认） -->
      <n-card title="提示词管理" class="mt-md">
        <template #header-extra>
          <n-text depth="3" class="font-xs">控制总结、投票与问答的生成风格</n-text>
        </template>
        <n-empty v-if="prompts.length === 0" description="暂无可配置的提示词" />
        <n-tabs v-else type="line" animated>
          <n-tab-pane
            v-for="p in prompts"
            :key="p.prompt_type"
            :name="p.prompt_type"
            :tab="promptLabels[p.prompt_type] || p.prompt_type"
          >
            <n-input v-model:value="p.content" type="textarea" :rows="10" placeholder="输入提示词内容..." />
            <div class="prompt-footer">
              <n-space align="center" :size="8">
                <n-tag v-if="p.is_default" type="info" size="small" round>默认</n-tag>
                <n-text depth="3" class="font-xs">保存后用于后续的生成任务</n-text>
              </n-space>
              <n-space :size="8">
                <n-popconfirm @positive-click="resetPromptContent(p)">
                  <template #trigger>
                    <n-button size="small" quaternary :loading="resettingPrompt === p.prompt_type">恢复默认</n-button>
                  </template>
                  将「{{ promptLabels[p.prompt_type] || p.prompt_type }}」恢复为系统默认内容，当前自定义内容无法找回，确定继续？
                </n-popconfirm>
                <n-button
                  type="primary"
                  size="small"
                  :loading="savingPrompt === p.prompt_type"
                  :disabled="savingPrompt !== null && savingPrompt !== p.prompt_type"
                  @click="savePrompt(p)"
                >
                  保存
                </n-button>
              </n-space>
            </div>
          </n-tab-pane>
        </n-tabs>
      </n-card>

      <!-- 分区三：助手 Bot 每日次数与助手运营策略 -->
      <div class="mt-md">
        <QAQuotaPanel />
        <QAAssistantPanel class="mt-md" />
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { onMounted, ref } from "vue";
import { useMessage } from "naive-ui";
import { getPrompts, resetPrompt, updatePrompt } from "@/api/modules";
import type { PromptInfo } from "@/api/modules";
import QAQuotaPanel from "@/components/QAQuotaPanel.vue";
import QAAssistantPanel from "@/components/QAAssistantPanel.vue";
import AIProfilesPanel from "@/components/AIProfilesPanel.vue";
import { saveError } from "@/composables/autosave";

const message = useMessage();

const firstLoading = ref(true);
const loadError = ref("");
const prompts = ref<PromptInfo[]>([]);
const savingPrompt = ref<string | null>(null);
const resettingPrompt = ref<string | null>(null);

const promptLabels: Record<string, string> = {
  summary: "总结提示词",
  poll: "投票提示词",
  qa: "QA 人格提示词",
};

const profilesPanel = ref<InstanceType<typeof AIProfilesPanel> | null>(null);

async function loadData(options: { silent?: boolean } = {}) {
  if (!options.silent) firstLoading.value = true;
  loadError.value = "";
  try {
    const promptsRes = await getPrompts();
    if (promptsRes.success) {
      prompts.value = promptsRes.data;
    }
  } catch (problem) {
    loadError.value = saveError(problem) || "加载 AI 配置失败";
    message.error("加载 AI 配置失败");
  } finally {
    if (!options.silent) firstLoading.value = false;
  }
}

async function savePrompt(p: PromptInfo) {
  if (savingPrompt.value) return;
  savingPrompt.value = p.prompt_type;
  try {
    const res = await updatePrompt(p.prompt_type, p.content);
    message[res.success ? "success" : "error"](res.message);
  } catch {
    message.error("保存提示词失败");
  } finally {
    savingPrompt.value = null;
  }
}

async function resetPromptContent(p: PromptInfo) {
  if (resettingPrompt.value) return;
  resettingPrompt.value = p.prompt_type;
  try {
    const res = await resetPrompt(p.prompt_type);
    if (res.success) {
      message.success(res.message);
      await loadData({ silent: true });
    }
  } catch {
    message.error("重置失败");
  } finally {
    resettingPrompt.value = null;
  }
}

onMounted(loadData);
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
  color: var(--sb-text-2);
}

.prompt-footer {
  margin-top: 12px;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
</style>
