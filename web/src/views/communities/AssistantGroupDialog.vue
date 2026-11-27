<template>
  <n-modal :show="true" preset="card" class="modal-responsive" :title="t('assistant.title') + ' · ' + group.title"
    :closable="!busy" :mask-closable="!busy" :close-on-esc="!busy" @update:show="close">
    <n-alert v-if="error" type="error">{{ t(error) }}</n-alert>
    <n-skeleton v-if="loading" text :repeat="3" />
    <n-space v-else vertical>
      <n-list v-if="items.length" bordered>
        <n-list-item v-for="g in items" :key="g.alias">
          <strong>{{ g.source_title }} · {{ g.alias }}</strong>
          <p v-if="g.current"><code>{{ g.ask ? '/ask ' + g.alias + ' …' : '' }}</code> <code v-if="g.summary">/summary {{ g.alias }}</code></p>
          <n-text v-else type="warning">{{ t("assistant.changed") }}</n-text>
          <n-space><n-button size="tiny" secondary :disabled="busy" @click="edit(g)">{{ t("dist.edit") }}</n-button>
            <n-popconfirm @positive-click="remove(g)"><template #trigger><n-button size="tiny" type="error" quaternary :disabled="busy">{{ t("assistant.revoke") }}</n-button></template>{{ t("assistant.revoke_hint") }}</n-popconfirm>
          </n-space>
        </n-list-item>
      </n-list>
      <n-empty v-else :description="t('assistant.none')" />
      <n-form label-placement="top" :disabled="busy">
        <n-form-item :label="t('dist.source')"><n-select v-model:value="source" :disabled="!!version" :options="channels.map(c=>({label:getChannelName(c.telegram_chat_id, c.username, c.title),value:c.id}))" /></n-form-item>
        <n-form-item :label="t('assistant.alias')"><n-input v-model:value="alias" :disabled="!!version" placeholder="news" :maxlength="32" /></n-form-item>
        <n-form-item :label="t('assistant.audience')"><n-select v-model:value="audience" :options="['members','admins'].map(value=>({value,label:t('assistant.'+value)}))" /></n-form-item>
        <n-space v-if="setting" vertical>
          <n-checkbox v-model:checked="ask" :disabled="!setting.assistant_enabled">{{ t("assistant.ask") }}</n-checkbox>
          <n-checkbox v-model:checked="summary" :disabled="!setting.summary_enabled">{{ t("assistant.summary") }}</n-checkbox>
          <n-text>{{ setting.model }} · {{ setting.byok ? "BYOK" : quote }}</n-text>
          <n-alert v-if="!setting.archive_enabled || !setting.assistant_enabled && !setting.summary_enabled" type="warning">{{ t("assistant.enable_ai") }}</n-alert>
        </n-space>
        <n-checkbox v-model:checked="consent" class="mt-md">{{ t("assistant.consent") }}</n-checkbox>
      </n-form>
      <n-space justify="end"><n-button v-if="version" :disabled="busy" @click="reset">{{ t("assistant.new") }}</n-button>
        <n-button type="primary" :loading="busy" :disabled="!valid" @click="save">{{ t("assistant.save") }}</n-button>
      </n-space>
    </n-space>
  </n-modal>
</template>
<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import { computed, onMounted, onUnmounted, ref, watch } from "vue";
import { isAxiosError } from "axios";
import api from "@/api/client";
import { getChannelAI, listManagedChats, type ChannelAIState, type ManagedChat } from "@/api/onboarding";
import { useI18n } from "@/i18n";

interface Grant {
  alias: string;
  version: string;
  source_asset: string;
  source_title: string;
  audience: string;
  ask: boolean;
  summary: boolean;
  current: boolean;
}
const props = defineProps<{community:string;group:ManagedChat}>();
const emit = defineEmits<{close:[]}>();
const {t} = useI18n();
const base = "/v1/communities/" + encodeURIComponent(props.community) + "/managed-chats/" + encodeURIComponent(props.group.id) + "/assistant";
const controller = new AbortController();
const items = ref<Grant[]>([]);
const channels = ref<ManagedChat[]>([]);
const setting = ref<ChannelAIState>();
const source = ref("");
const alias = ref("");
const version = ref("");
const audience = ref("admins");
const ask = ref(false);
const summary = ref(false);
const consent = ref(false);
const loading = ref(true);
const busy = ref(false);
const error = ref("");
const quote = computed(() => {
  const p=setting.value?.platform_price;
  if (!p) return t("assistant.enable_ai");
  return t("assistant.quote",{model:p.model,input:p.input_micros_per_1m/1000000,output:p.output_micros_per_1m/1000000});
});
const valid = computed(() => setting.value?.archive_enabled && (setting.value.byok || setting.value.platform_price)
  && /^[a-z][a-z0-9_-]{0,31}$/.test(alias.value) && consent.value
  && (ask.value || summary.value) && (!ask.value || setting.value.assistant_enabled) && (!summary.value || setting.value.summary_enabled));
function close(show:boolean) { if (!show && !busy.value) emit("close"); }
async function refresh() {
  const {data}=await api.get<{data:{items:Grant[]}}>(base,{signal:controller.signal});
  items.value=data.data.items;
}
function reset() {
  version.value="";source.value="";alias.value="";ask.value=false;summary.value=false;consent.value=false;audience.value="admins";
}
function edit(g:Grant) {
  version.value=g.version;source.value=g.source_asset;alias.value=g.alias;audience.value=g.audience;
  ask.value=g.ask;summary.value=g.summary;consent.value=false;
}
async function save() {
  if (!valid.value || busy.value || !setting.value) return;
  busy.value=true;error.value="";
  try {
    await api.put(base+"/"+encodeURIComponent(alias.value),{
      source_asset:source.value,version:version.value,channel_version:setting.value.version,
      audience:audience.value,ask:ask.value,summary:summary.value,share_with_group:true,
      price_version:setting.value.byok?"":setting.value.platform_price?.price_version,
    });
    await refresh();reset();
  } catch(e) {
    const code = isAxiosError(e) ? e.response?.data?.code : "";
    error.value = code === "ASSISTANT_ADMIN_REQUIRED" ? "assistant.bot_admin"
      : code === "ASSISTANT_SOURCE_RIGHTS" ? "assistant.source_rights" : "assistant.changed";
  }
  finally {busy.value=false;}
}
async function remove(g:Grant) {
  busy.value=true;
  try {
    await api.delete(base+"/"+encodeURIComponent(g.alias),{params:{version:g.version}});
    await refresh();reset();
  } catch {error.value="assistant.changed";}
  finally {busy.value=false;}
}
watch(source,async id=>{
  setting.value=undefined;consent.value=false;
  if (!id)return;
  try { const p=await getChannelAI(props.community,id,controller.signal);if(id===source.value) setting.value=p; }
  catch { if(id===source.value&&!controller.signal.aborted)error.value="mguard.error"; }
});
onMounted(async()=>{
  try {
    const [,assets]=await Promise.all([refresh(),listManagedChats(props.community,controller.signal)]);
    channels.value=assets.filter(c=>c.chat_type==="channel");
  } catch {if(!controller.signal.aborted)error.value="mguard.error";}
  finally {loading.value=false;}
});
onUnmounted(()=>controller.abort());
</script>
