<template>
  <n-card size="small" :title="t('deployment_env.title')">
    <template #header-extra>
      <n-button size="small" :loading="loading" :disabled="busy" @click="load">
        {{ t('deployment_env.refresh') }}
      </n-button>
    </template>
    <n-tabs v-model:value="section" type="line" class="deployment-note">
      <n-tab name="general" :disabled="mutating">{{ t("deployment_env.general") }}</n-tab>
      <n-tab name="merchant" :disabled="mutating">{{ t("deployment_env.merchant") }}</n-tab>
    </n-tabs>
    <n-alert v-if="error" type="error" class="deployment-note">{{ error }}</n-alert>
    <n-alert v-if="state?.pending" type="info" class="deployment-note">
      {{ t('deployment_env.pending') }}
    </n-alert>
    <n-skeleton v-if="loading && !state" text :repeat="3" />
    <template v-if="state">
      <n-form label-placement="top" :disabled="busy">
        <section v-for="group in fieldGroups" :key="group.title">
          <h3 v-if="group.title" class="deployment-provider">{{ group.title }}</h3>
          <div class="deployment-fields">
            <n-form-item v-for="field in group.fields" :key="field.key" :label="fieldLabel(field.key)">
              <n-input-group>
                <n-select
                  v-if="field.key === 'PADDLE_ENVIRONMENT'"
                  :value="valueOf(field) || null"
                  :options="paddleModes"
                  :placeholder="t('deployment_env.default')"
                  @update:value="edit(field.key, typeof $event === 'string' ? $event : null)"
                />
                <n-input
                  v-else
                  :value="valueOf(field)"
                  :type="field.secret ? 'password' : field.kind === 'json' ? 'textarea' : 'text'"
                  :autosize="field.kind === 'json' ? { minRows: 2, maxRows: 6 } : false"
                  :input-props="{ inputmode: field.kind === 'integer' ? 'numeric' : 'text', autocomplete: field.secret ? 'new-password' : 'off' }"
                  :placeholder="t(field.secret && field.set && !hasChange(field.key) ? 'deployment_env.configured' : 'deployment_env.default')"
                  @update:value="edit(field.key, $event)"
                />
                <n-button :disabled="!field.set && !hasChange(field.key)" @click="edit(field.key, null)">
                  {{ t('deployment_env.reset') }}
                </n-button>
              </n-input-group>
              <template v-if="merchantHints[field.key]" #feedback>
                {{ t(merchantHints[field.key], { example: starsExample }) }}
              </template>
            </n-form-item>
          </div>
        </section>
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
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { useAuthSession } from "@/api/auth";
import {
  applyDeploymentSettings, readDeploymentSettings, saveDeploymentSettings,
  type DeploymentSetting, type DeploymentSettings, type DeploymentSettingsScope,
} from "@/api/deployment-settings";
import { useI18n } from "@/i18n";

const { t } = useI18n();
const { session } = useAuthSession();
const message = useMessage();
const section = ref<DeploymentSettingsScope>("general");
const account = computed(() => {
  const auth = session.value;
  return auth?.authenticated && auth.is_platform_owner && auth.user_id
    ? JSON.stringify([auth.user_id, auth.tenant_id])
    : "";
});
const state = ref<DeploymentSettings>();
type Draft = Record<string, string | null>;
const drafts = ref<Record<DeploymentSettingsScope, Draft>>({ general: {}, merchant: {} });
const changes = computed({
  get: () => drafts.value[section.value],
  set: (value: Draft) => { drafts.value[section.value] = value; },
});
const loading = ref(false);
const saving = ref(false);
const applying = ref(false);
const error = ref("");
const dirty = computed(() => Object.keys(changes.value).length > 0);
const mutating = computed(() => saving.value || applying.value);
const busy = computed(() => loading.value || mutating.value);
let request: AbortController | undefined;

const providers = [
  { title: "Stripe", prefix: "STRIPE_" },
  { title: "Paddle", prefix: "PADDLE_" },
  { title: "Telegram Stars", prefix: "TELEGRAM_STARS_" },
];
const starsPrices = "TELEGRAM_STARS_PLAN_PRICES";
const starsExample = '{"pro":{"1":120,"12":1200}}';
const merchantLabels: Record<string, string> = {
  STRIPE_SECRET_KEY: "api_key",
  STRIPE_WEBHOOK_SECRET: "signing_secret",
  STRIPE_RETURN_URL: "return_url",
  PADDLE_API_KEY: "api_key",
  PADDLE_WEBHOOK_SECRET: "signing_secret",
  PADDLE_PRODUCT_ID: "product_id",
  PADDLE_CHECKOUT_URL: "checkout_url",
  PADDLE_ENVIRONMENT: "paddle_mode",
  [starsPrices]: "stars_prices",
  TELEGRAM_STARS_SUPPORT_TEXT: "stars_support",
};
const merchantHints: Record<string, string> = {
  PADDLE_ENVIRONMENT: "deployment_env.paddle_mode_help",
  [starsPrices]: "deployment_env.stars_prices_help",
  TELEGRAM_STARS_SUPPORT_TEXT: "deployment_env.stars_support_help",
};
const paddleModes = computed(() => [
  { label: t("deployment_env.paddle_live"), value: "live" },
  { label: t("deployment_env.paddle_sandbox"), value: "sandbox" },
]);
function providerOf(key: string) {
  return providers.find(group => key.startsWith(group.prefix));
}
const fieldGroups = computed(() => {
  const fields = state.value?.settings ?? [];
  if (section.value === "general") return [{ title: "", fields }];
  return providers.map(group => ({
    title: group.title,
    fields: fields.filter(field => providerOf(field.key) === group),
  })).filter(group => group.fields.length > 0);
});
function fieldLabel(key: string) {
  const label = merchantLabels[key];
  return label ? t("deployment_env." + label) : key;
}

function startRequest() {
  const scope = section.value;
  const actor = account.value;
  const controller = new AbortController();
  request = controller;
  const current = () => request === controller && !controller.signal.aborted && section.value === scope && account.value === actor;
  return { scope, signal: controller.signal, current };
}

function hasChange(key: string) {
  return Object.prototype.hasOwnProperty.call(changes.value, key);
}

function valueOf(field: DeploymentSetting) {
  if (hasChange(field.key)) return changes.value[field.key] ?? "";
  return field.secret ? "" : field.value ?? "";
}

function edit(key: string, value: string | null) {
  if (busy.value || !state.value) return;
  changes.value[key] = value;
}

function acceptState(result: DeploymentSettings, scope: DeploymentSettingsScope) {
  // An older server may ignore the new query parameter. Do not reuse its
  // general version or restart controls in the merchant view.
  const valid = scope === "merchant"
    ? result.settings.length > 0 && result.settings.every(field => providerOf(field.key))
    : result.settings.every(field => !providerOf(field.key));
  if (!valid) {
    state.value = undefined;
    error.value = t("deployment_env.unavailable");
    return false;
  }
  state.value = result;
  return true;
}

function showError(cause: unknown) {
  const status = isAxiosError(cause) ? cause.response?.status : 0;
  error.value = t(status === 409 ? "deployment_env.changed" : status === 404 ? "deployment_env.unavailable" : "deployment_env.failed");
}

async function load() {
  if (!account.value || busy.value) return;
  const operation = startRequest();
  loading.value = true;
  error.value = "";
  try {
    const result = await readDeploymentSettings(operation.scope, operation.signal);
    if (operation.current()) acceptState(result, operation.scope);
  } catch (cause) {
    if (operation.current()) showError(cause);
  } finally {
    if (operation.current()) loading.value = false;
  }
}

async function save() {
  if (!account.value || !state.value || busy.value || !dirty.value) return;
  const draft = { ...changes.value };
  const prices = draft[starsPrices];
  if (section.value === "merchant" && typeof prices === "string") {
    try {
      JSON.parse(prices);
    } catch {
      error.value = t("deployment_env.stars_prices_invalid");
      return;
    }
  }
  const version = state.value.version;
  const operation = startRequest();
  saving.value = true;
  error.value = "";
  try {
    const result = await saveDeploymentSettings(operation.scope, version, draft, operation.signal);
    if (!operation.current() || !acceptState(result, operation.scope)) return;
    changes.value = {};
    message.success(t("deployment_env.saved"));
  } catch (cause) {
    if (operation.current()) showError(cause);
  } finally {
    if (operation.current()) saving.value = false;
  }
}

async function apply() {
  if (!account.value || !state.value?.can_apply || busy.value || dirty.value || !state.value.pending) return;
  const expected = state.value.version;
  const operation = startRequest();
  applying.value = true;
  error.value = "";
  try {
    const version = await applyDeploymentSettings(operation.scope, expected, operation.signal);
    for (let n = 0; n < 30 && operation.current(); n++) {
      await new Promise<void>((resolve) => window.setTimeout(resolve, 2000));
      if (!operation.current()) return;
      try {
        const result = await readDeploymentSettings(operation.scope, operation.signal);
        if (!operation.current() || !acceptState(result, operation.scope)) return;
        if (result.applied_version >= version) {
          message.success(t("deployment_env.applied"));
          return;
        }
      } catch {
        // The control plane can be briefly unavailable while roles restart.
      }
    }
    if (operation.current()) error.value = t("deployment_env.check_later");
  } catch (cause) {
    if (operation.current()) showError(cause);
  } finally {
    if (operation.current()) applying.value = false;
  }
}

watch([section, account], ([, actor], [, previousActor]) => {
  request?.abort();
  if (actor !== previousActor) drafts.value = { general: {}, merchant: {} };
  state.value = undefined;
  loading.value = false;
  saving.value = false;
  applying.value = false;
  error.value = "";
  if (actor) void load();
}, { immediate: true, flush: "sync" });
onBeforeUnmount(() => request?.abort());
</script>

<style scoped>
.deployment-note { margin-bottom: 16px; }
.deployment-provider { margin: 12px 0; font-size: 1rem; color: var(--sb-text); }
.deployment-fields {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 300px), 1fr));
  gap: 0 20px;
}
.deployment-fields :deep(.n-form-item-label) { overflow-wrap: anywhere; }
</style>
