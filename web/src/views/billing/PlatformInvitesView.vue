<template>
  <section>
    <h2 class="page-title">{{ t("platform.invites.title") }}</h2>
    <n-card v-if="showPolicy" size="small" :title="t('platform.registration.title')">
      <n-alert v-if="policyError" type="error">{{ policyError }}</n-alert>
      <n-space align="center" justify="space-between" wrap>
        <n-text>{{ t("platform.registration.hint") }}</n-text>
        <n-switch :value="policy?.public_enabled ?? false" :disabled="!policy || saving" :loading="saving"
          :aria-label="t('platform.registration.title')" @update:value="setPublic" />
      </n-space>
    </n-card>
    <n-card size="small" :class="{ 'mt-md': showPolicy }" :title="t('platform.invites.issue')">
      <n-form inline label-placement="top" @submit.prevent="create">
        <n-form-item :label="t('platform.invites.uses')">
          <n-input-number v-model:value="maxUses" :min="1" :precision="0" />
        </n-form-item>
        <n-form-item :label="t('platform.invites.hours')">
          <n-input-number v-model:value="hours" :min="1" :precision="0" />
        </n-form-item>
        <n-form-item label=" ">
          <n-button type="primary" attr-type="submit" :loading="creating" :disabled="!hours || !maxUses">
            {{ t("platform.invites.issue") }}
          </n-button>
        </n-form-item>
      </n-form>
    </n-card>
    <n-card class="mt-md" size="small" :title="t('platform.invites.issued')">
      <n-alert v-if="error" type="error">{{ error }}</n-alert>
      <n-spin :show="loading">
        <n-empty v-if="!items.length && !loading && !error" :description="t('platform.invites.empty')" />
        <n-list v-else>
          <n-list-item v-for="invite in items" :key="invite.code">
            <n-space align="center" justify="space-between" wrap>
              <div>
                <n-text code>{{ invite.code }}</n-text>
                <div>{{ invite.used_count }} / {{ invite.max_uses }}<template v-if="invite.expires_at"> · {{ new Date(invite.expires_at).toLocaleString() }}</template></div>
              </div>
              <n-text v-if="invite.disabled" depth="3">{{ t("platform.invites.disabled") }}</n-text>
              <n-popconfirm v-else @positive-click="disable(invite)">
                <template #trigger><n-button size="small" :loading="disabling === invite.code">{{ t("platform.invites.disable") }}</n-button></template>
                {{ t("platform.invites.confirm") }}
              </n-popconfirm>
            </n-space>
          </n-list-item>
        </n-list>
      </n-spin>
    </n-card>
  </section>
</template>

<script setup lang="ts">
import { onMounted, ref } from "vue";
import api from "@/api/client";
import { fetchSession } from "@/api/auth";
import { useI18n } from "@/i18n";
import { saveError } from "@/composables/autosave";

interface Invite {
  code: string;
  max_uses: number;
  used_count: number;
  expires_at?: string;
  disabled: boolean;
}
const { t } = useI18n();
const maxUses = ref<number | null>(1);
const hours = ref<number | null>(24);
const items = ref<Invite[]>([]);
const error = ref("");
const loading = ref(false);
const creating = ref(false);
const disabling = ref("");

interface RegistrationPolicy { public_enabled: boolean; revision: number }
const policy = ref<RegistrationPolicy | null>(null);
const showPolicy = ref(false);
const policyError = ref("");
const saving = ref(false);

async function loadPolicy() {
  try {
    showPolicy.value = (await fetchSession()).deploy_mode === "saas";
    if (showPolicy.value) {
      const { data } = await api.get<{ data: RegistrationPolicy }>("/v1/admin/registration");
      policy.value = data.data;
    }
  } catch (err) {
    policyError.value = saveError(err) || t("platform.registration.error");
  }
}

async function setPublic(enabled: boolean) {
  if (!policy.value || saving.value) return;
  saving.value = true;
  policyError.value = "";
  try {
    const { data } = await api.put<{ data: RegistrationPolicy }>("/v1/admin/registration", {
      public_enabled: enabled, revision: policy.value.revision,
    });
    policy.value = data.data;
  } catch (err) {
    policyError.value = saveError(err) || t("platform.registration.error");
    await loadPolicy();
  } finally {
    saving.value = false;
  }
}

async function reload() {
  loading.value = true;
  error.value = "";
  try {
    const { data } = await api.get<{ data: { items: Invite[] } }>("/v1/admin/invites");
    items.value = data.data.items;
  } catch (err) {
    error.value = saveError(err) || t("platform.invites.error");
  } finally {
    loading.value = false;
  }
}

async function create() {
  if (creating.value || !maxUses.value || !hours.value) return;
  creating.value = true;
  error.value = "";
  try {
    const { data } = await api.post<{data: Invite}>("/v1/admin/invites", { max_uses: maxUses.value, ttl_hours: hours.value });
    items.value = [data.data, ...items.value];
  } catch (err) {
    error.value = saveError(err) || t("platform.invites.error");
  } finally {
    creating.value = false;
  }
}

async function disable(invite: Invite) {
  disabling.value = invite.code;
  error.value = "";
  try {
    await api.delete("/v1/admin/invites/" + encodeURIComponent(invite.code));
    invite.disabled = true;
  } catch (err) {
    error.value = saveError(err) || t("platform.invites.error");
  } finally {
    disabling.value = "";
  }
}
onMounted(reload);
onMounted(loadPolicy);
</script>
