<template>
  <n-card size="small" :title="t('deployment_env.title')">
    <template #header-extra>
      <n-button size="small" :loading="loading" :disabled="busy" @click="load">
        {{ t('deployment_env.refresh') }}
      </n-button>
    </template>
    <n-alert v-if="error" type="error" class="deployment-note">{{ error }}</n-alert>
    <n-alert v-if="state?.pending" type="info" class="deployment-note">
      {{ t('deployment_env.pending') }}
    </n-alert>
    <template v-if="state">
      <n-form label-placement="top" class="deployment-fields" :disabled="busy">
        <n-form-item v-for="field in state.settings" :key="field.key" :label="field.key">
          <n-input-group>
            <n-input
              :value="valueOf(field)"
              :type="field.secret ? 'password' : 'text'"
              :input-props="{ inputmode: field.kind === 'integer' ? 'numeric' : 'text', autocomplete: field.secret ? 'new-password' : 'off' }"
              :placeholder="t(field.secret && field.set && !hasChange(field.key) ? 'deployment_env.configured' : 'deployment_env.default')"
              @update:value="edit(field.key, $event)"
            />
            <n-button :disabled="!field.set && !hasChange(field.key)" @click="edit(field.key, null)">
              {{ t('deployment_env.reset') }}
            </n-button>
          </n-input-group>
        </n-form-item>
      </n-form>
      <n-space justify="end">
        <n-button :disabled="!dirty || busy" @click="changes = {}">{{ t('deployment_env.discard') }}</n-button>
        <n-button type="primary" :disabled="!dirty || busy" @click="save">{{ t('deployment_env.save') }}</n-button>
        <n-popconfirm v-if="state.can_apply" @positive-click="apply">
          <template #trigger>
            <n-button type="primary" secondary :disabled="!state.pending || dirty || busy" :loading="applying">
              {{ t('deployment_env.apply') }}
            </n-button>
          </template>
          {{ t('deployment_env.confirm') }}
        </n-popconfirm>
      </n-space>
    </template>
  </n-card>
</template>

<script setup lang="ts">
import { isAxiosError } from "axios";
import { useMessage } from "naive-ui";
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { applyDeploymentSettings, readDeploymentSettings, saveDeploymentSettings, type DeploymentSetting, type DeploymentSettings } from "@/api/deployment-settings";
import { useI18n } from "@/i18n";

const { t } = useI18n();
const message = useMessage();
const state = ref<DeploymentSettings>();
const changes = ref<Record<string, string | null>>({});
const loading = ref(false);
const saving = ref(false);
const applying = ref(false);
const error = ref("");
const dirty = computed(() => Object.keys(changes.value).length > 0);
const busy = computed(() => saving.value || applying.value);
let disposed = false;

function hasChange(key: string) {
  return Object.prototype.hasOwnProperty.call(changes.value, key);
}

function valueOf(field: DeploymentSetting) {
  if (hasChange(field.key)) return changes.value[field.key] ?? "";
  return field.value ?? "";
}

function edit(key: string, value: string | null) {
  changes.value[key] = value;
}

function showError(cause: unknown) {
  const status = isAxiosError(cause) ? cause.response?.status : 0;
  error.value = t(status === 409 ? "deployment_env.changed" : status === 404 ? "deployment_env.unavailable" : "deployment_env.failed");
}

async function load() {
  loading.value = true;
  error.value = "";
  try {
    state.value = await readDeploymentSettings();
  } catch (cause) {
    showError(cause);
  } finally {
    loading.value = false;
  }
}

async function save() {
  if (!state.value || busy.value || !dirty.value) return;
  saving.value = true;
  error.value = "";
  try {
    state.value = await saveDeploymentSettings(state.value.version, changes.value);
    changes.value = {};
    message.success(t("deployment_env.saved"));
  } catch (cause) {
    showError(cause);
  } finally {
    saving.value = false;
  }
}

async function apply() {
  if (!state.value || busy.value || dirty.value || !state.value.pending) return;
  applying.value = true;
  error.value = "";
  try {
    const version = await applyDeploymentSettings(state.value.version);
    for (let n = 0; n < 30 && !disposed; n++) {
      await new Promise<void>((resolve) => window.setTimeout(resolve, 2000));
      if (disposed) return;
      try {
        state.value = await readDeploymentSettings();
        if (state.value.applied_version >= version) {
          message.success(t("deployment_env.applied"));
          return;
        }
      } catch {
        // The control plane can be briefly unavailable while roles restart.
      }
    }
    if (!disposed) error.value = t("deployment_env.check_later");
  } catch (cause) {
    showError(cause);
  } finally {
    applying.value = false;
  }
}

onMounted(load);
onBeforeUnmount(() => { disposed = true; });
</script>

<style scoped>
.deployment-note { margin-bottom: 16px; }
.deployment-fields {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 300px), 1fr));
  gap: 0 20px;
}
.deployment-fields :deep(.n-form-item-label) { overflow-wrap: anywhere; }
</style>
