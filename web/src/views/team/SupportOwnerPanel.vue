<template>
  <n-card size="small" :title="t('support.title')">
    <n-collapse class="mb-md">
      <n-collapse-item name="scope" :title="t('support.prepare')">
        <n-space vertical>
          <n-text depth="3">{{ t("support.code_hint") }}</n-text>
          <n-select v-model:value="community" :options="communities.map(c=>({label:c.name,value:c.id}))" :placeholder="t('dist.community')" />
          <n-select v-model:value="asset" :options="assets.map(a=>({label:getChannelName(a.telegram_chat_id, a.username, a.title),value:a.id}))" :placeholder="t('support.asset')" />
          <n-input-number v-if="selected?.chat_type==='channel'" v-model:value="message" :min="1" :max="2147483647" :precision="0" :placeholder="t('support.optional_message')" />
          <n-input v-if="scope" :value="scope" readonly :aria-label="t('support.scope')" />
          <n-alert v-if="error" type="error">{{ t(error) }}</n-alert>
        </n-space>
      </n-collapse-item>
    </n-collapse>
    <SupportTickets view="owner" />
  </n-card>
</template>
<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import {computed,onMounted,onUnmounted,ref,watch} from "vue";
import {listCommunities,listManagedChats,type Community,type ManagedChat} from "@/api/onboarding";
import SupportTickets from "@/components/SupportTickets.vue";
import {useI18n} from "@/i18n";
const props=defineProps<{tenant:string}>();
const {t}=useI18n();
const communities=ref<Community[]>([]),assets=ref<ManagedChat[]>([]);
const community=ref(""),asset=ref(""),message=ref<number|null>(null),error=ref("");
const selected=computed(()=>assets.value.find(a=>a.id===asset.value));
const scope=computed(()=>selected.value?[props.tenant,community.value,asset.value,...(message.value?[String(message.value)]:[])].join("/"):"");
const abort=new AbortController();
onMounted(async()=>{try{communities.value=(await listCommunities()).items;community.value=communities.value[0]?.id??"";}catch{error.value="support.unavailable";}});
watch(community,async id=>{
  asset.value="";assets.value=[];error.value="";
  if(!id)return;
  try{const list=await listManagedChats(id,abort.signal);if(id===community.value)assets.value=list;}
  catch{if(!abort.signal.aborted)error.value="support.unavailable";}
});
watch(asset,()=>message.value=null);
onUnmounted(()=>abort.abort());
</script>
