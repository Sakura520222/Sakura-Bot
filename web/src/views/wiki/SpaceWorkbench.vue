<template>
  <section class="space-workbench">
    <h2 class="page-title">{{ t("spaces.title") }}</h2>
    <n-alert v-if="error" type="error" closable @close="error = ''">{{
      error
    }}</n-alert>
    <n-space align="end" wrap>
      <n-form-item :label="t('spaces.community')"
        ><n-select
          v-model:value="cid"
          :options="communities.map((c) => ({ label: c.name, value: c.id }))"
          class="space-select"
      /></n-form-item>
      <n-form-item :label="t('spaces.space')"
        ><n-select
          v-model:value="id"
          :options="spaces.map((s) => ({ label: s.name, value: s.id }))"
          class="space-select"
      /></n-form-item>
      <n-form-item v-if="admin"
        ><n-button @click="creating = true">{{
          t("spaces.create")
        }}</n-button></n-form-item
      >
    </n-space>
    <n-spin :show="loading">
      <n-empty
        v-if="!current && !loading"
        :description="t('spaces.no_spaces')"
      />
      <n-tabs v-if="current" :key="current.id" type="line" animated>
        <n-tab-pane name="reader" :tab="t('spaces.read')"
          ><PublicSpaceView :private-base="base + '/read'"
        /></n-tab-pane>
        <n-tab-pane
          v-if="editor || reviewer"
          name="drafts"
          :tab="t('spaces.drafts')"
          ><SpaceEdits
            :base="base"
            :cid="cid"
            :editor="editor"
            :reviewer="reviewer"
            :admin="admin"
            :space="current"
            @changed="reload"
        /></n-tab-pane>
        <n-tab-pane v-if="admin" name="settings" :tab="t('spaces.settings')"
          ><SpaceAccess
            :key="current.id"
            :cid="cid"
            :base="base"
            :space="current"
            @changed="reload"
        /></n-tab-pane>
        <n-tab-pane v-if="pay" name="builds" :tab="t('spaces.builds')"
          ><SpaceBuilds :base="base" :cid="cid"
        /></n-tab-pane>
      </n-tabs>
    </n-spin>
    <n-modal
      v-model:show="creating"
      preset="card"
      class="space-dialog"
      :title="t('spaces.create')"
    >
      <n-form @submit.prevent="create"
        ><n-form-item :label="t('spaces.name')"
          ><n-input v-model:value="name" :maxlength="120"
        /></n-form-item>
        <n-form-item :label="t('spaces.slug')"
          ><n-input
            v-model:value="slug"
            :maxlength="64"
            placeholder="community-news"
        /></n-form-item>
        <n-button
          type="primary"
          attr-type="submit"
          :disabled="!name.trim() || !validSlug || !cid"
          :loading="saving"
          >{{ t("spaces.create") }}</n-button
        ></n-form
      >
    </n-modal>
  </section>
</template>
<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { listCommunities, type Community } from "@/api/onboarding";
import {
  spaceGet,
  spaceWrite,
  spacesURL,
  type WikiSpace,
} from "@/api/wiki-spaces";
import { useAuthSession } from "@/api/auth";
import { useBusinessPermissions } from "@/api/business-roles";
import { useI18n } from "@/i18n";
import { saveError } from "@/composables/autosave";
import PublicSpaceView from "./PublicSpaceView.vue";
import SpaceEdits from "./SpaceEdits.vue";
import SpaceAccess from "./SpaceAccess.vue";
import SpaceBuilds from "./SpaceBuilds.vue";
const { t } = useI18n(),
  { session } = useAuthSession();
const communities = ref<Community[]>([]),
  cid = ref(""),
  roles = ref<Record<string, string>>({}),
  id = ref(""),
  spaces = ref<WikiSpace[]>([]);
const current = computed(() => spaces.value.find((s) => s.id === id.value)),
  base = computed(() => spacesURL(cid.value, id.value));
const role = (...wanted: string[]) =>
  wanted.includes(roles.value[cid.value] || "") ||
  session.value?.roles?.some((r) => wanted.includes(r)) === true;
const businessPermissions=useBusinessPermissions(cid);
const pay = computed(() => role("tenant_owner", "tenant_admin"));
const admin = computed(() => pay.value || role("community_admin")),
  editor = computed(() => admin.value || role("operator") || businessPermissions.value.includes("wiki.draft.edit")),
  reviewer = computed(() => admin.value || role("moderator") || businessPermissions.value.includes("wiki.draft.review"));
const loading = ref(false),
  error = ref(""),
  creating = ref(false),
  saving = ref(false),
  name = ref(""),
  slug = ref("");
const validSlug = computed(() => /^[a-z0-9]+(-[a-z0-9]+)*$/.test(slug.value));
let seq = 0;
async function reload(preferred?: string) {
  if (!cid.value) return;
  const request = ++seq;
  loading.value = true;
  error.value = "";
  try {
    const rows = (await spaceGet<WikiSpace[]>(spacesURL(cid.value))) || [];
    if (request !== seq) return;
    spaces.value = rows;
    const select = preferred || id.value;
    id.value = rows.some((s) => s.id === select) ? select : rows[0]?.id || "";
  } catch (e) {
    if (request === seq) {
      error.value = saveError(e) || t("spaces.error");
      spaces.value = [];
      id.value = "";
    }
  } finally {
    if (request === seq) loading.value = false;
  }
}
watch(cid, () => {
  spaces.value = [];
  id.value = "";
  void reload();
});
onMounted(async () => {
  try {
    const data = await listCommunities();
    communities.value = data.items || [];
    roles.value = data.community_roles || {};
    cid.value = communities.value[0]?.id || "";
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
  }
});
async function create() {
  if (!cid.value || saving.value) return;
  saving.value = true;
  try {
    const s = await spaceWrite<WikiSpace>("post", spacesURL(cid.value), {
      name: name.value.trim(),
      slug: slug.value,
    });
    creating.value = false;
    name.value = "";
    slug.value = "";
    await reload(s.id);
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
    creating.value = false;
  } finally {
    saving.value = false;
  }
}
</script>
<style scoped>
.space-workbench {
  display: grid;
  gap: 16px;
  min-width: 0;
}
.space-select {
  width: min(230px, 75vw);
}
.space-dialog {
  width: min(460px, calc(100vw - 32px));
}
</style>
