<template>
  <section class="index-settings">
    <div class="index-heading">
      <strong>{{ t("onboarding.index.label") }}</strong>
      <n-switch
        v-if="state"
        :value="state.enabled"
        :disabled="searching || (!state.enabled && !canEnable)"
        :loading="saving"
        :aria-label="t('onboarding.index.label')"
        @update:value="save"
      />
    </div>
    <n-skeleton v-if="loading" text :repeat="2" />
    <template v-if="state">
      <p>{{ t("onboarding.index.hint") }}</p>
      <template v-if="!state.enabled">
        <n-select v-model:value="credential" :options="options" :disabled="saving" :placeholder="t('onboarding.index.provider')" :aria-label="t('onboarding.index.provider')" />
        <template v-if="credential">
          <n-form-item :label="t('onboarding.index.model')" :show-feedback="false">
            <n-input v-model:value="model" :disabled="saving" />
          </n-form-item>
          <n-form-item :label="t('onboarding.index.dimension')" :show-feedback="false">
            <n-input-number v-model:value="dimension" :min="1" :max="4096" :precision="0" :disabled="saving" />
          </n-form-item>
        </template>
        <p v-if="!options.length">{{ t("onboarding.index.need_key") }}</p>
      </template>
      <template v-else>
        <p>{{ state.embedding.model }} · {{ t("onboarding.index.revision", { revision: state.indexed_revision }) }}</p>
        <n-alert v-if="state.retrying" type="warning">{{ t("onboarding.index.retrying") }}</n-alert>
        <form class="search" @submit.prevent="search">
          <n-input v-model:value="query" :maxlength="1024" :placeholder="t('onboarding.index.query')" :aria-label="t('onboarding.index.query')" />
          <n-button attr-type="submit" :loading="searching" :disabled="saving || !query.trim()">{{ t("onboarding.index.search") }}</n-button>
        </form>
        <n-list v-if="hits?.length" bordered>
          <n-list-item v-for="hit in hits" :key="hit.message_id"><span class="snippet">{{ hit.text }}</span></n-list-item>
        </n-list>
        <p v-else-if="hits">{{ t("onboarding.index.empty") }}</p>
      </template>
    </template>
    <n-alert v-if="error" type="error" role="status">{{ t(error) }}</n-alert>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from "vue";
import { listBYOKCredentials, type BYOKCredentialItem } from "@/api/billing";
import { getArchiveIndex, searchArchive, setArchiveIndex, type ArchiveHit, type ArchiveIndexState } from "@/api/onboarding";
import { useI18n } from "@/i18n";

const props = defineProps<{ community: string; asset: string }>();
const { t } = useI18n();
const controller = new AbortController();
const state = ref<ArchiveIndexState | null>(null);
const credentials = ref<BYOKCredentialItem[]>([]);
const credential = ref<string | null>(null);
const model = ref("");
const dimension = ref<number | null>(null);
const hits = ref<ArchiveHit[] | null>(null);
const query = ref("");
const loading = ref(true);
const saving = ref(false);
const searching = ref(false);
const error = ref("");
const options = computed(() => [
  ...(state.value?.allow_default ? [{ label: t("onboarding.index.instance"), value: "" }] : []),
  ...credentials.value.filter(c => c.enabled).map(c => ({ label: c.name, value: c.id })),
]);
const canEnable = computed(() => credential.value === "" ? state.value?.allow_default :
  !!credential.value && !!model.value.trim() && !!dimension.value);

function update(value: ArchiveIndexState) {
  state.value = value;
  credential.value = value.enabled ? value.credential_id : value.allow_default ? "" : null;
  model.value = value.enabled ? value.embedding.model : value.default_embedding.model;
  dimension.value = value.enabled ? value.embedding.dimension : value.default_embedding.dimension;
}

onMounted(async () => {
  try {
    const settings = await getArchiveIndex(props.community, props.asset, controller.signal);
    update(settings);
    credentials.value = (await listBYOKCredentials()).items;
  } catch {
    if (!controller.signal.aborted && (!state.value || !state.value.allow_default)) error.value = "onboarding.index.unavailable";
  } finally { loading.value = false; }
});
onUnmounted(() => controller.abort());

async function save(enabled: boolean) {
  if (!state.value || saving.value) return;
  saving.value = true;
  error.value = "";
  try {
    update(await setArchiveIndex(props.community, props.asset, {
      enabled, credential_id: credential.value ?? "",
      embedding: credential.value ? { model: model.value.trim(), dimension: dimension.value ?? 0 } : state.value.default_embedding,
    }));
    hits.value = null;
  } catch { error.value = "onboarding.archive.save_error"; }
  finally { saving.value = false; }
}

async function search() {
  if (!query.value.trim() || searching.value) return;
  searching.value = true;
  error.value = "";
  hits.value = null;
  try { hits.value = await searchArchive(props.community, props.asset, query.value.trim(), controller.signal); }
  catch { if (!controller.signal.aborted) error.value = "onboarding.index.search_error"; }
  finally { searching.value = false; }
}
</script>

<style scoped>
.index-settings { display: grid; gap: 10px; border-top: 1px solid var(--sb-border); padding-top: 12px; }
.index-heading, .search { display: flex; justify-content: space-between; gap: 12px; align-items: center; }
.index-settings p { margin: 0; color: var(--sb-text-2); }
.snippet { white-space: pre-wrap; overflow-wrap: anywhere; }
.n-list { max-height: 30vh; overflow: auto; }
</style>
