<template>
  <n-card class="mt-md" size="small" :title="t('ops.mapping.title')">
    <template #header-extra><n-button size="small" :loading="loading" @click="restart">{{ t("flows.refresh") }}</n-button></template>
    <n-alert v-if="error" type="error">{{ error }}</n-alert>
    <n-spin :show="loading">
      <n-empty v-if="!items.length && !error && !loading" :description="t('ops.mapping.empty')" />
      <n-list v-else>
        <n-list-item v-for="row in items" :key="row.id">
          <n-space align="center" justify="space-between">
            <div><n-text code>{{ row.reference }}</n-text> · {{ t("ops.mapping." + row.status) }}</div>
            <n-button size="small" @click="choose(row)">{{ t("ops.mapping.choose") }}</n-button>
          </n-space>
        </n-list-item>
      </n-list>
    </n-spin>
    <n-space v-if="pages.length || more" class="mt-md">
      <n-button size="small" :disabled="!pages.length || loading" @click="previous">{{ t("ops.mapping.previous") }}</n-button>
      <n-button size="small" :disabled="!more || loading" @click="next">{{ t("ops.mapping.next") }}</n-button>
    </n-space>
    <n-modal v-model:show="showDialog" preset="card" :title="t('ops.mapping.choose')" style="width:min(520px,calc(100vw - 32px))"
      :closable="!saving" :mask-closable="!saving" :close-on-esc="!saving">
      <n-space vertical>
        <n-text>{{ target?.reference }} · {{ t("ops.mapping.hint") }}</n-text>
        <n-input-group>
          <n-input v-model:value="search" :maxlength="64" :placeholder="t('ops.mapping.search')" @keyup.enter="findAssets" />
          <n-button @click="findAssets">{{ t("ops.mapping.find") }}</n-button>
        </n-input-group>
        <n-select v-model:value="selected" :options="assetOptions" :placeholder="t('ops.mapping.choose')" :loading="fetchingAssets" />
        <n-button v-if="moreAssets" size="small" :disabled="fetchingAssets" @click="loadAssets(true)">{{ t("ops.mapping.more_assets") }}</n-button>
        <n-alert v-if="dialogError" type="error">{{ dialogError }}</n-alert>
      </n-space>
      <template #footer>
        <n-space justify="end">
          <n-button :disabled="saving" @click="showDialog=false">{{ t("ops.mapping.cancel") }}</n-button>
          <n-button type="primary" :loading="saving" :disabled="!selected || fetchingAssets" @click="confirm">{{ t("ops.mapping.confirm") }}</n-button>
        </n-space>
      </template>
    </n-modal>
  </n-card>
</template>

<script setup lang="ts">
import { useChannelLabels } from "@/composables/useChannelLabels";
import { computed, onMounted, ref } from "vue";
import { useMessage } from "naive-ui";
import api from "@/api/client";
import { saveError } from "@/composables/autosave";
import { useI18n } from "@/i18n";

interface Mapping { id: string; reference: string; status: "unresolved" | "conflict"; version: string }
interface Asset { id: string; chat_id: string; alias?: string; title?: string }
interface Page<T> { items: T[]; more: boolean }
const base = "/v1/admin/channel-mappings";
const { t } = useI18n();
const message = useMessage();
const items = ref<Mapping[]>([]), more = ref(false), loading = ref(false), error = ref("");
const after = ref(""), pages = ref<string[]>([]);
const target = ref<Mapping | null>(null), selected = ref<string | null>(null), showDialog = ref(false);
const assets = ref<Asset[]>([]), search = ref(""), activeSearch = ref(""), fetchingAssets = ref(false), moreAssets = ref(false);
const dialogError = ref(""), saving = ref(false);
let assetRequest = 0;
const { channelName, loadChannelLabels } = useChannelLabels();
const assetOptions = computed(() => assets.value.map(a => ({value:a.id,label:channelName(a.chat_id, a.alias, a.title)})));

async function load() {
  loading.value = true;
  error.value = "";
  try {
    const { data } = await api.get<{ data: Page<Mapping> }>(base, {params:{after:after.value || undefined}});
    items.value = data.data.items;
    more.value = data.data.more;
  } catch (e) {
    items.value = [];
    more.value = false;
    error.value = saveError(e) || t("ops.error");
  } finally { loading.value = false; }
}
function restart() { after.value = ""; pages.value=[]; void load(); }
function next() { if (more.value && items.value.length) { pages.value.push(after.value); after.value=items.value[items.value.length-1].id; void load(); } }
function previous() { after.value=pages.value.pop() || ""; void load(); }
function choose(row:Mapping) {
  target.value=row;
  selected.value=null;
  search.value="";
  dialogError.value="";
  showDialog.value=true;
  findAssets();
}
function findAssets() { activeSearch.value=search.value.trim(); selected.value=null; void loadAssets(false); }
async function loadAssets(append:boolean) {
  const seq = ++assetRequest;
  fetchingAssets.value=true;
  if (!append) { assets.value=[]; moreAssets.value=false; }
  try {
    const list=assets.value;
    const {data} = await api.get<{data:Page<Asset>}>(base+"/assets",{params:{q:activeSearch.value || undefined, after:append && list.length ? list[list.length-1].id : undefined}});
    if (seq === assetRequest) {
      assets.value = [...list, ...data.data.items];
      moreAssets.value = data.data.more;
      if (data.data.items.some((asset) => asset.title === undefined)) void loadChannelLabels();
    }
  } catch(e) { if(seq===assetRequest) dialogError.value=saveError(e)||t("ops.error"); }
  finally { if(seq===assetRequest) fetchingAssets.value=false; }
}
async function confirm() {
  if(!target.value || !selected.value || saving.value) return;
  saving.value=true;
  dialogError.value="";
  try {
    await api.put(base+"/"+target.value.id,{version:target.value.version,managed_chat_id:selected.value});
    showDialog.value=false;
    message.success(t("ops.mapping.linked"));
    await load();
  } catch(e) {
    dialogError.value=saveError(e)||t("ops.error");
    if ((e as {response?:{status?:number}})?.response?.status === 409) {
      showDialog.value=false;
      message.warning(dialogError.value);
      await load();
    }
  } finally { saving.value=false; }
}
onMounted(load);
</script>
