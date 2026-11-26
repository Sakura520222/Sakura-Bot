<template>
  <div class="page">
    <header class="page-header">
      <div>
        <h2 class="page-title">模型与提示词</h2>
        <p class="page-subtitle">
          统一管理 AI 厂商与用途绑定、信封加密 BYOK 凭据及系统提示词模板；单次推理不设人为 Token 硬截断。
        </p>
      </div>
      <n-button
        v-if="canManageProfiles"
        type="primary"
        :loading="profilesPanel?.saving"
        :disabled="!profilesPanel || profilesPanel.busy || !profilesPanel.dirty"
        @click="profilesPanel?.save()"
      >
        保存厂商、模型与用途
      </n-button>
    </header>

    <AIProfilesPanel v-if="canManageProfiles" ref="profilesPanel" class="mt-md" />

    <template v-if="firstLoading">
      <n-card class="mt-md"><n-skeleton text :repeat="6" /></n-card>
      <n-card class="mt-md"><n-skeleton text :repeat="5" /></n-card>
    </template>

    <n-card v-else-if="loadError" class="mt-md">
      <n-result status="error" title="配置加载失败" :description="loadError">
        <template #footer>
          <n-button type="primary" @click="loadData()">重新加载</n-button>
        </template>
      </n-result>
    </n-card>

    <template v-else>

      <!-- BYOK 加密凭据托管（RFC §8.2 / §11.3：AES-256-GCM 信封加密 + 分模式 SSRF 防护，零平台 Token 收费） -->
      <n-card title="BYOK 自有密钥托管" class="mt-md">
        <template #header-extra>
          <n-space align="center" :size="8">
            <n-tag size="small" type="success" round>零平台 Token 收费</n-tag>
            <n-tag size="small" :type="byokDeployMode === 'saas' ? 'warning' : 'info'" round>
              {{ byokDeployMode === "saas" ? "仅允许公网 HTTPS 端点" : "自部署允许本机/内网端点" }}
            </n-tag>
            <n-button size="small" type="primary" secondary @click="showByokModal = true">添加 BYOK 凭据</n-button>
          </n-space>
        </template>

        <n-empty v-if="byokItems.length === 0" description="尚未配置独立的信封加密 BYOK 凭据（可随时按需添加）" />
        <n-data-table v-else :columns="byokColumns" :data="byokItems" :bordered="false" size="small" />
      </n-card>

      <!-- 集中化提示词模板库 -->
      <n-card v-if="legacyAccess" title="提示词模板库" class="mt-md">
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
                  将「{{ promptLabels[p.prompt_type] || p.prompt_type }}」恢复为系统默认内容，确定继续？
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
    </template>

    <n-modal v-model:show="showByokModal" preset="card" title="添加 BYOK 加密凭据" style="max-width: 520px">
      <n-form label-placement="top">
        <n-form-item label="凭据名称">
          <n-input v-model:value="byokName" placeholder="例如：openai-prod 或 ollama-local" />
        </n-form-item>
        <n-form-item label="协议类型">
          <n-select v-model:value="byokProvider" :options="byokProviderOptions" />
        </n-form-item>
        <n-form-item label="接口地址 (Base URL)">
          <n-input
            v-model:value="byokBaseUrl"
            placeholder="https://api.openai.com/v1 或 http://127.0.0.1:11434/v1"
          />
        </n-form-item>
        <n-form-item label="API Key（提交后采用 AES-256-GCM 信封加密存储，永不明文回显）">
          <n-input v-model:value="byokApiKey" type="password" show-password-on="click" placeholder="sk-..." />
        </n-form-item>
        <n-form-item label="模型物理上下文窗口（Tokens，仅用于安全分块防超窗）">
          <n-input-number v-model:value="byokContextWindow" :min="4096" :max="2000000" :step="8192" style="width: 100%" />
        </n-form-item>
      </n-form>
      <template #footer>
        <n-space justify="end">
          <n-button @click="showByokModal = false">取消</n-button>
          <n-button type="primary" :loading="savingByok" @click="handleCreateByok">加密保存</n-button>
        </n-space>
      </template>
    </n-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, h, onMounted, ref } from "vue";
import { useAuthSession } from "@/api/auth";
import { NButton, NPopconfirm, NTag, useMessage, type DataTableColumns } from "naive-ui";
import { getPrompts, resetPrompt, updatePrompt } from "@/api/modules";
import type { PromptInfo } from "@/api/modules";
import {
  createBYOKCredential,
  deleteBYOKCredential,
  listBYOKCredentials,
  type BYOKCredentialItem,
} from "@/api/billing";
import AIProfilesPanel from "@/components/AIProfilesPanel.vue";
import { saveError } from "@/composables/autosave";

const message = useMessage();
const { session } = useAuthSession();
const legacyAccess = computed(() => session.value?.legacy_admin_access === true);
const canManageProfiles = computed(() => session.value?.deploy_mode === "saas"
  ? session.value?.is_platform_owner === true : legacyAccess.value);


const firstLoading = ref(true);
const loadError = ref("");
const prompts = ref<PromptInfo[]>([]);
const savingPrompt = ref<string | null>(null);
const resettingPrompt = ref<string | null>(null);
const profilesPanel = ref<InstanceType<typeof AIProfilesPanel> | null>(null);

const byokItems = ref<BYOKCredentialItem[]>([]);
const byokDeployMode = ref("self_hosted");
const showByokModal = ref(false);
const savingByok = ref(false);
const byokProviderOptions = [
  { label: "OpenAI 兼容接口", value: "openai_compatible" },
  { label: "OpenAI", value: "openai" },
  { label: "DeepSeek", value: "deepseek" },
  { label: "Ollama / 本地推理", value: "ollama" },
];

const byokName = ref("");
const byokProvider = ref("openai_compatible");
const byokBaseUrl = ref("");
const byokApiKey = ref("");
const byokContextWindow = ref<number | null>(128000);

const promptLabels: Record<string, string> = {
  summary: "总结提示词",
  poll: "投票提示词",
  qa: "QA 人格提示词",
};

const byokColumns: DataTableColumns<BYOKCredentialItem> = [
  { title: "名称", key: "name" },
  { title: "协议", key: "provider", render: (row) => h(NTag, { size: "small", bordered: false }, () => row.provider) },
  { title: "Base URL", key: "base_url", ellipsis: { tooltip: true } },
  { title: "密钥摘要", key: "key_hint" },
  { title: "上下文窗口", key: "context_window", render: (row) => row.context_window.toLocaleString() },
  {
    title: "操作",
    key: "actions",
    width: 90,
    render: (row) =>
      h(
        NPopconfirm,
        { onPositiveClick: () => handleDeleteByok(row.id) },
        {
          trigger: () => h(NButton, { size: "tiny", type: "error", quaternary: true }, () => "删除"),
          default: () => `确认删除 BYOK 凭据「${row.name}」？`,
        },
      ),
  },
];

async function loadData(options: { silent?: boolean } = {}) {
  if (!options.silent) firstLoading.value = true;
  loadError.value = "";
  try {
    const [promptsRes, byokRes] = await Promise.all([
      legacyAccess.value ? getPrompts() : null,
      listBYOKCredentials(),
    ]);
    if (promptsRes?.success) {
      prompts.value = promptsRes.data;
    }
    byokItems.value = byokRes.items;
    byokDeployMode.value = byokRes.outbound_mode ?? byokRes.deploy_mode;
  } catch (problem) {
    loadError.value = saveError(problem) || "加载模型与提示词配置失败";
    message.error("加载模型与提示词配置失败");
  } finally {
    if (!options.silent) firstLoading.value = false;
  }
}

async function handleCreateByok() {
  if (!byokName.value.trim() || !byokBaseUrl.value.trim() || !byokApiKey.value.trim()) {
    message.warning("请填写完整的名称、Base URL 与 API Key");
    return;
  }
  savingByok.value = true;
  try {
    await createBYOKCredential({
      name: byokName.value,
      provider: byokProvider.value,
      base_url: byokBaseUrl.value,
      api_key: byokApiKey.value,
      context_window: byokContextWindow.value ?? 128000,
    });
    message.success("BYOK 凭据已加密保存");
    showByokModal.value = false;
    byokName.value = "";
    byokBaseUrl.value = "";
    byokApiKey.value = "";
    await loadData({ silent: true });
  } catch (problem) {
    message.error(saveError(problem) || "保存 BYOK 凭据失败");
  } finally {
    savingByok.value = false;
  }
}

async function handleDeleteByok(id: string) {
  try {
    await deleteBYOKCredential(id);
    message.success("已删除 BYOK 凭据");
    await loadData({ silent: true });
  } catch (problem) {
    message.error(saveError(problem) || "删除 BYOK 凭据失败");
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
  color: var(--sb-text-muted);
}

.prompt-footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-top: 12px;
  flex-wrap: wrap;
}
</style>
