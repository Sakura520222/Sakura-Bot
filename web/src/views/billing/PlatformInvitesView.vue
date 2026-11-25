<template>
  <section>
    <h2 class="page-title">{{ t("platform.invites.title") }}</h2>
    <n-card size="small" :title="t('platform.invites.issue')">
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
</script>
