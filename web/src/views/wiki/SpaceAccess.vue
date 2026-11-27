<template>
  <n-space vertical size="large">
    <n-alert v-if="error" type="error">{{ error }}</n-alert>
    <n-card size="small" :title="t('spaces.settings')"
      ><n-form @submit.prevent="save">
        <n-form-item :label="t('spaces.name')"
          ><n-input v-model:value="name" :maxlength="120"
        /></n-form-item>
        <n-form-item :label="t('spaces.enable_public')"
          ><n-switch
            v-model:value="enabled"
            :aria-label="t('spaces.enable_public')"
        /></n-form-item>
        <p>{{ t("spaces.visibility_hint") }}</p>
        <n-space>
          <n-button
            type="primary"
            attr-type="submit"
            :loading="busy"
            :disabled="!name.trim()"
            >{{ t("spaces.save") }}</n-button
          >
          <a
            v-if="space.public_current"
            :href="'/w/' + space.slug"
            target="_blank"
            rel="noopener"
            >{{ t("spaces.open_public") }}</a
          >
          <n-popconfirm @positive-click="remove"
            ><template #trigger
              ><n-button :disabled="busy">{{
                t("spaces.delete")
              }}</n-button></template
            >{{ t("spaces.delete_confirm") }}</n-popconfirm
          >
        </n-space></n-form
      >
    </n-card>
    <n-card size="small" :title="t('spaces.sources')">
      <p>{{ t("spaces.source_hint") }}</p>
      <n-spin :show="loading"
        ><n-empty v-if="!chats.length" :description="t('spaces.empty')" />
        <n-list
          ><n-list-item v-for="a in chats" :key="a.id"
            ><n-space justify="space-between" align="center">
              <div>
                {{ getChannelName(a.telegram_chat_id, a.username, a.title) }}
              </div>
              <n-select
                :aria-label="getChannelName(a.telegram_chat_id, a.username, a.title)"
                style="width: 14em"
                :value="policy(a.id)"
                :options="policyOptions"
                :disabled="busy"
                @update:value="(val: string) => setGrant(a.id, val)"
              /> </n-space></n-list-item></n-list
      ></n-spin>
    </n-card>
    <n-card size="small" :title="t('spaces.readers')">
      <p>{{ t("spaces.reader_hint") }}</p>
      <n-space
        ><n-select
          v-if="members.length"
          v-model:value="user"
          filterable
          style="width: 220px"
          :options="
            members.map((m) => ({
              value: m.user_id,
              label: m.display_name || m.username,
            }))
          "
          :placeholder="t('spaces.member')"
        />
        <n-input
          v-else
          v-model:value="user"
          :placeholder="t('spaces.member_id')"
          :maxlength="32"
        />
        <n-button :disabled="!user || busy" @click="changeReader(user, true)">{{
          t("spaces.allow")
        }}</n-button></n-space
      >
      <n-list
        ><n-list-item v-for="uid in readers" :key="uid"
          ><n-space justify="space-between" align="center">
            <span>{{
              members.find((m) => m.user_id === uid)?.display_name || uid
            }}</span>
            <n-button
              size="small"
              :disabled="busy"
              @click="changeReader(uid, false)"
              >{{ t("spaces.revoke") }}</n-button
            >
          </n-space></n-list-item
        ></n-list
      >
    </n-card>
    <SpaceDomainSettings :cid="cid" :base="base" :space="space" />
  </n-space>
</template>
<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import SpaceDomainSettings from "./SpaceDomainSettings.vue";
import { computed, onMounted, ref, watch } from "vue";
import {
  spaceGet,
  spaceWrite,
  type WikiSpace,
  type Grant,
} from "@/api/wiki-spaces";
import { listManagedChats, type ManagedChat } from "@/api/onboarding";
import type { Member, TeamOverview } from "@/api/team";
import { useAuthSession } from "@/api/auth";
import { useI18n } from "@/i18n";
import { saveError } from "@/composables/autosave";
const props = defineProps<{ cid: string; base: string; space: WikiSpace }>(),
  emit = defineEmits<{ changed: [] }>();
const { t } = useI18n(),
  { session } = useAuthSession();
const name = ref(""),
  enabled = ref(false),
  busy = ref(false),
  loading = ref(false),
  error = ref(""),
  grants = ref<Grant[]>([]),
  chats = ref<ManagedChat[]>([]);
const readers = ref<string[]>([]),
  members = ref<Member[]>([]),
  user = ref("");
watch(
  () => props.space,
  (sp) => {
    name.value = sp.name;
    enabled.value = sp.enabled;
  },
  { immediate: true },
);
const policyOptions = computed(() =>
  ["off", "private", "public"].map((value) => ({
    value,
    label: t("spaces." + value),
  })),
);
function policy(id: string) {
  const g = grants.value.find((x) => x.asset_id === id);
  return g?.enabled ? (g.public ? "public" : "private") : "off";
}
async function load() {
  loading.value = true;
  try {
    const [g, c, u] = await Promise.all([
      spaceGet<Grant[]>(props.base + "/grants"),
      listManagedChats(props.cid, new AbortController().signal),
      spaceGet<string[]>(props.base + "/readers"),
    ]);
    grants.value = g || [];
    chats.value = c || [];
    readers.value = u || [];
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
  } finally {
    loading.value = false;
  }
}
onMounted(async () => {
  await load();
  if (
    session.value?.roles?.some(
      (r) => r === "tenant_owner" || r === "tenant_admin",
    )
  ) {
    try {
      members.value = (await spaceGet<TeamOverview>("/v1/team")).members || [];
    } catch {
      /* Community admins can select a tenant member by account ID. */
    }
  }
});
async function run(action: () => Promise<unknown>) {
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await action();
    await load();
    emit("changed");
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
    await load();
    emit("changed");
  } finally {
    busy.value = false;
  }
}
function save() {
  return run(() =>
    spaceWrite("put", props.base, {
      name: name.value.trim(),
      enabled: enabled.value,
      version: props.space.version,
    }),
  );
}
async function remove() {
  if (busy.value) return;
  busy.value = true;
  try {
    await spaceWrite("delete", props.base, { version: props.space.version });
    emit("changed");
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
  } finally {
    busy.value = false;
  }
}
function setGrant(id: string, val: string) {
  const g = grants.value.find((x) => x.asset_id === id);
  return run(() =>
    spaceWrite("put", props.base + "/grants/" + id, {
      version: g?.version || 0,
      enabled: val !== "off",
      public: val === "public",
    }),
  );
}
function changeReader(uid: string, allow: boolean) {
  return run(async () => {
    await spaceWrite(
      "put",
      props.base + "/readers/" + encodeURIComponent(uid),
      { enabled: allow },
    );
    user.value = "";
  });
}
</script>
