<template>
  <section>
    <h2 class="page-title">{{ t("integrations.title") }}</h2>
    <n-form-item :label="t('flows.community')">
      <n-select
        v-model:value="cid"
        :disabled="busy"
        :options="communities.map((c) => ({ label: c.name, value: c.id }))"
        @update:value="changeCommunity"
      />
    </n-form-item>
    <n-alert v-if="error" class="mb-md" type="error">{{ error }}</n-alert>
    <n-alert
      v-if="secret"
      class="mb-md"
      type="info"
      closable
      @close="secret = ''"
    >
      <p>{{ t("integrations.once") }}</p>
      <n-input
        :value="secret"
        readonly
        type="textarea"
        :autosize="{ minRows: 1, maxRows: 3 }"
      />
    </n-alert>
    <template v-if="cid && loaded">
      <n-card size="small" :title="t('integrations.keys')">
        <n-form label-placement="top" @submit.prevent="newKey">
          <n-form-item :label="t('flows.name')"
            ><n-input v-model:value="keyName" :maxlength="100"
          /></n-form-item>
          <n-form-item :label="t('integrations.scope')"
            ><n-select v-model:value="scopes" multiple :options="scopeOptions"
          /></n-form-item>
          <n-form-item :label="t('integrations.expiry')"
            ><n-input-number v-model:value="days" :min="0" :precision="0"
          /></n-form-item>
          <n-button
            attr-type="submit"
            :disabled="busy || !keyName.trim() || !scopes.length"
            >{{ t("integrations.issue") }}</n-button
          >
        </n-form>
        <n-list v-if="keys.length"
          ><n-list-item v-for="k in keys" :key="k.id">
            <n-space align="center" justify="space-between" wrap>
              <div>
                <n-text strong>{{ k.name }}</n-text>
                <div>
                  {{ k.scopes.join(", ") }} ·
                  {{
                    k.expires_at
                      ? new Date(k.expires_at * 1000).toLocaleDateString()
                      : t("integrations.no_expiry")
                  }}
                </div>
              </div>
              <n-space>
                <n-popconfirm @positive-click="rotate('keys', k.id)"
                  ><template #trigger
                    ><n-button size="small" :disabled="busy">{{
                      t("integrations.rotate")
                    }}</n-button></template
                  >{{ t("integrations.rotate_hint") }}</n-popconfirm
                >
                <n-popconfirm @positive-click="drop('keys', k.id)"
                  ><template #trigger
                    ><n-button size="small" :disabled="busy">{{
                      t("integrations.revoke")
                    }}</n-button></template
                  >{{ t("integrations.revoke_hint") }}</n-popconfirm
                >
              </n-space>
            </n-space>
          </n-list-item></n-list
        >
      </n-card>
      <n-card size="small" class="mt-md" title="Webhook">
        <n-form
          v-if="hooksAvailable"
          label-placement="top"
          @submit.prevent="newHook"
        >
          <n-form-item :label="t('flows.name')"
            ><n-input v-model:value="hookName" :maxlength="100"
          /></n-form-item>
          <n-form-item :label="t('integrations.endpoint')"
            ><n-input
              v-model:value="endpoint"
              placeholder="https://"
              :maxlength="2048"
          /></n-form-item>
          <n-form-item :label="t('flows.trigger')"
            ><n-select v-model:value="topic" :options="topicOptions"
          /></n-form-item>
          <n-button
            attr-type="submit"
            :disabled="busy || !hookName.trim() || !endpoint.trim()"
            >{{ t("integrations.subscribe") }}</n-button
          >
        </n-form>
        <n-text v-else depth="3">{{ t("integrations.kek") }}</n-text>
        <n-list v-if="hooks.length"
          ><n-list-item v-for="h in hooks" :key="h.id">
            <n-space align="center" justify="space-between" wrap>
              <div>
                <n-text strong>{{ h.name }}</n-text>
                <div>{{ h.endpoint }} · {{ topicLabel(h.topic) }}</div>
              </div>
              <n-space>
                <n-popconfirm @positive-click="rotate('webhooks', h.id)"
                  ><template #trigger
                    ><n-button size="small" :disabled="busy">{{
                      t("integrations.rotate")
                    }}</n-button></template
                  >{{ t("integrations.rotate_hint") }}</n-popconfirm
                >
                <n-popconfirm @positive-click="drop('webhooks', h.id)"
                  ><template #trigger
                    ><n-button size="small" :disabled="busy">{{
                      t("integrations.revoke")
                    }}</n-button></template
                  >{{ t("integrations.revoke_hint") }}</n-popconfirm
                >
              </n-space>
            </n-space>
          </n-list-item></n-list
        >
      </n-card>
      <n-card size="small" class="mt-md" :title="t('integrations.deliveries')">
        <template #header-extra
          ><n-button size="small" :loading="busy" @click="refresh">{{
            t("flows.refresh")
          }}</n-button></template
        >
        <n-empty
          v-if="!deliveries.length"
          :description="t('integrations.empty')"
        />
        <n-list v-else
          ><n-list-item v-for="d in deliveries" :key="d.id">
            <n-space align="center" justify="space-between" wrap>
              <div>
                {{ hooks.find((h) => h.id === d.hook_id)?.name }} ·
                {{ topicLabel(d.topic) }} · {{ t("integrations." + d.state) }}
                <div>
                  {{ new Date(d.updated_at * 1000).toLocaleString() }}
                  <span v-if="d.response_code"
                    >· HTTP {{ d.response_code }}</span
                  >
                </div>
              </div>
              <n-button
                v-if="d.state === 'failed'"
                size="small"
                :disabled="busy"
                @click="retry(d.id)"
                >{{ t("flows.retry") }}</n-button
              >
            </n-space>
          </n-list-item></n-list
        >
      </n-card>
    </template>
  </section>
</template>
<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import api from "@/api/client";
import { listCommunities, type Community } from "@/api/onboarding";
import { saveError } from "@/composables/autosave";
import { useI18n } from "@/i18n";

interface Key {
  id: string;
  name: string;
  scopes: string[];
  expires_at: number;
}
interface Hook {
  id: string;
  name: string;
  endpoint: string;
  topic: string;
}
interface Delivery {
  id: string;
  hook_id: string;
  topic: string;
  state: string;
  updated_at: number;
  response_code: number;
}
interface Overview {
  keys: Key[] | null;
  hooks: Hook[] | null;
  deliveries: Delivery[] | null;
  hooks_available: boolean;
}
const { t } = useI18n();
const communities = ref<Community[]>([]),
  cid = ref(""),
  keys = ref<Key[]>([]),
  hooks = ref<Hook[]>([]),
  deliveries = ref<Delivery[]>([]);
const keyName = ref(""),
  scopes = ref(["assets.read"]),
  days = ref<number | null>(90);
const hookName = ref(""),
  endpoint = ref(""),
  topic = ref("chat.bound");
const secret = ref(""),
  error = ref(""),
  busy = ref(false),
  loaded = ref(false),
  hooksAvailable = ref(false);
const scopeOptions = ["assets.read", "workflows.read", "workflows.run"].map(
  (value) => ({ label: value, value }),
);
const topicLabel = (value: string) =>
  t("flows.trigger_" + value.replace(".", "_"));
const topicOptions = computed(() =>
  ["chat.bound", "archive.message", "archive.removed"].map((value) => ({
    label: topicLabel(value),
    value,
  })),
);
const path = computed(
  () => "/v1/communities/" + encodeURIComponent(cid.value) + "/integrations",
);
async function load() {
  const { data } = await api.get<{ data: Overview }>(path.value);
  keys.value = data.data.keys ?? [];
  hooks.value = data.data.hooks ?? [];
  deliveries.value = data.data.deliveries ?? [];
  hooksAvailable.value = data.data.hooks_available;
  loaded.value = true;
}
async function action(fn: () => Promise<void>) {
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await fn();
  } catch (e) {
    error.value = saveError(e) || t("integrations.error");
  } finally {
    busy.value = false;
  }
}
function refresh() {
  void action(load);
}
function changeCommunity() {
  loaded.value = false;
  secret.value = "";
  keyName.value = "";
  hookName.value = "";
  endpoint.value = "";
  refresh();
}
function newKey() {
  void action(async () => {
    const { data } = await api.post(path.value + "/keys", {
      name: keyName.value,
      scopes: scopes.value,
      expires_at: days.value
        ? Math.floor(Date.now() / 1000) + Math.round(days.value) * 86400
        : 0,
    });
    secret.value = data.data.secret;
    keyName.value = "";
    await load();
  });
}
function newHook() {
  void action(async () => {
    const { data } = await api.post(path.value + "/webhooks", {
      name: hookName.value,
      topic: topic.value,
      endpoint: endpoint.value,
    });
    secret.value = data.data.secret;
    hookName.value = "";
    endpoint.value = "";
    await load();
  });
}
function rotate(resource: "webhooks" | "keys", id: string) {
  void action(async () => {
    secret.value = "";
    const { data } = await api.post(
      path.value + "/" + resource + "/" + id + "/rotate",
      {},
    );
    secret.value = data.data.secret;
    await load();
  });
}
function drop(resource: "webhooks" | "keys", id: string) {
  void action(async () => {
    await api.delete(path.value + "/" + resource + "/" + id);
    secret.value = "";
    await load();
  });
}
function retry(id: string) {
  void action(async () => {
    await api.post(path.value + "/deliveries/" + id + "/retry", {});
    await load();
  });
}
onMounted(() => {
  void action(async () => {
    communities.value = (await listCommunities()).items;
    cid.value = communities.value[0]?.id ?? "";
    if (cid.value) await load();
  });
});
</script>
