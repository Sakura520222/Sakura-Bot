<template>
  <n-skeleton v-if="loading" text :repeat="2" />
  <n-space v-else vertical>
    <n-alert v-if="error" type="error" role="status">{{ error }}</n-alert>
    <n-button v-if="!state" size="small" @click="load">{{ t('onboarding.retry') }}</n-button>
    <template v-else>
      <n-space align="center">
        <n-tag :type="state.enabled ? 'success' : 'default'" size="small">
          {{ t(state.enabled ? 'channelIndex.collecting' : 'channelIndex.inactive') }}
        </n-tag>
        <n-tag v-if="state.public_consent" size="small" type="info">{{ t('channelIndex.published') }}</n-tag>
      </n-space>
      <n-space>
        <n-popconfirm v-if="!state.enabled" @positive-click="capture(true)">
          <template #trigger>
            <n-button size="small" type="primary" :loading="saving">{{ t('channelIndex.enroll') }}</n-button>
          </template>
          {{ t('channelIndex.enrollPrompt') }}
        </n-popconfirm>
        <template v-else>
          <n-popconfirm @positive-click="publish(!state?.public_consent)">
            <template #trigger>
              <n-button size="small" :loading="saving">{{ t(state.public_consent ? 'channelIndex.unpublish' : 'channelIndex.publish') }}</n-button>
            </template>
            {{ t(state.public_consent ? 'channelIndex.unpublishPrompt' : 'channelIndex.publishPrompt') }}
          </n-popconfirm>
          <n-popconfirm @positive-click="capture(false)">
            <template #trigger>
              <n-button size="small" :loading="saving">{{ t('channelIndex.stop') }}</n-button>
            </template>
            {{ t('channelIndex.stopPrompt') }}
          </n-popconfirm>
          <n-button v-if="historyAvailable && !showHistory" size="small" :disabled="saving" @click="showDevices">
            {{ t('channelIndex.history') }}
          </n-button>
        </template>
      </n-space>
      <n-alert v-if="jobStarted" type="success" role="status">{{ t('channelIndex.historyQueued') }}</n-alert>
      <n-space v-if="state.enabled && showHistory" vertical>
        <n-select v-model:value="device" :options="devices" :loading="loadingDevices" :placeholder="t('channelIndex.device')" />
        <n-form-item :label="t('channelIndex.days')" :show-feedback="false">
          <n-input-number v-model:value="days" :min="1" :max="365" />
        </n-form-item>
        <n-form-item :label="t('channelIndex.messages')" :show-feedback="false">
          <n-input-number v-model:value="messages" :min="1" :max="10000" />
        </n-form-item>
        <n-popconfirm @positive-click="startHistory">
          <template #trigger>
            <n-button size="small" :loading="saving" :disabled="!device || days === null || messages === null">
              {{ t('channelIndex.history') }}
            </n-button>
          </template>
          {{ t('channelIndex.historyPrompt') }}
        </n-popconfirm>
      </n-space>
    </template>
  </n-space>
</template>

<script setup lang="ts">
import { onMounted, onUnmounted, ref } from "vue";
import { isAxiosError } from "axios";
import { getChannelIndexEnrollment, setChannelIndexCapture, setChannelIndexPublication, startChannelIndexHistory, type ChannelIndexEnrollment } from "@/api/channel-index";
import { edgeDevices } from "@/api/edge-relay";
import { useI18n } from "@/i18n";

const props = defineProps<{ community: string; asset: string; historyAvailable: boolean }>();
const { t } = useI18n();
const state = ref<ChannelIndexEnrollment | null>(null);
const loading = ref(false);
const saving = ref(false);
const error = ref("");
const showHistory = ref(false);
const loadingDevices = ref(false);
const devices = ref<{ label: string; value: string }[]>([]);
const device = ref<string | null>(null);
const days = ref<number | null>(7);
const messages = ref<number | null>(500);
const jobStarted = ref(false);
const controller = new AbortController();

function status(cause: unknown) {
  const message = isAxiosError(cause) ? cause.response?.data?.message : null;
  return typeof message === "string" && message ? message : t("channelIndex.error");
}

async function load() {
  loading.value = true;
  error.value = "";
  try {
    state.value = await getChannelIndexEnrollment(props.community, props.asset, controller.signal);
  } catch (cause) {
    if (!controller.signal.aborted) error.value = status(cause);
  } finally {
    loading.value = false;
  }
}

async function save(change: (revision: number) => Promise<ChannelIndexEnrollment>) {
  if (!state.value || saving.value) return;
  saving.value = true;
  error.value = "";
  try {
    state.value = await change(state.value.revision);
    if (!state.value.enabled) showHistory.value = false;
  } catch (cause) {
    if (isAxiosError(cause) && cause.response?.status === 409) await load();
    if (!controller.signal.aborted) error.value = status(cause);
  } finally {
    saving.value = false;
  }
}

const capture = (enabled: boolean) => save(revision => setChannelIndexCapture(props.community, props.asset, revision, enabled));
const publish = (enabled: boolean) => save(revision => setChannelIndexPublication(props.community, props.asset, revision, enabled));

async function showDevices() {
  showHistory.value = true;
  loadingDevices.value = true;
  error.value = "";
  try {
    const data = await edgeDevices();
    devices.value = data.items.filter(item => item.owned && item.state === "active").map(item => ({ label: item.name, value: item.id }));
    if (!devices.value.length) error.value = t("channelIndex.noDevices");
  } catch (cause) {
    error.value = status(cause);
  } finally {
    loadingDevices.value = false;
  }
}

async function startHistory() {
  if (!state.value?.enabled || !device.value || days.value === null || messages.value === null || saving.value) return;
  saving.value = true;
  error.value = "";
  jobStarted.value = false;
  try {
    await startChannelIndexHistory(props.community, props.asset, state.value.revision, device.value, days.value, messages.value);
    jobStarted.value = true;
  } catch (cause) {
    if (isAxiosError(cause) && cause.response?.status === 409) await load();
    error.value = status(cause);
  } finally {
    saving.value = false;
  }
}

onMounted(load);
onUnmounted(() => controller.abort());
</script>
