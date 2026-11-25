<template>
  <div class="page">
    <header class="page-header"><h2 class="page-title">{{ t(admin ? "shared.review" : "shared.ask") }}</h2></header>
    <n-card class="mt-md" :title="t(admin ? 'shared.applications' : 'shared.sources')">
      <template #header-extra><n-button secondary size="small" :loading="loading" @click="load(false)">{{ t("ai.completion.reload") }}</n-button></template>
      <n-space vertical>
        <n-radio-group v-if="admin" v-model:value="filter" @update:value="load(false)">
          <n-radio-button value="pending">{{ t("shared.pending") }}</n-radio-button>
          <n-radio-button value="approved">{{ t("shared.approved") }}</n-radio-button>
        </n-radio-group>
        <n-alert v-if="error" type="error" role="alert">{{ error }}</n-alert>
        <n-skeleton v-if="loading && !items.length" text :repeat="3" />
        <n-empty v-else-if="!items.length && !error" :description="t(admin ? 'shared.no_applications' : 'shared.no_sources')" />
        <n-list v-else-if="admin">
          <n-list-item v-for="item in items" :key="item.id">
            <n-space vertical>
              <strong>{{ item.name }}</strong><n-text depth="3">{{ t("ai.review.tenant") }} · {{ item.tenant_id }}</n-text>
              <n-space>
                <n-button v-if="item.state==='pending'" type="primary" size="small" :disabled="saving" @click="review(item,true)">{{ t("shared.approve") }}</n-button>
                <n-button secondary size="small" :disabled="saving" @click="review(item,false)">{{ t(item.state==="approved" ? "shared.revocation" : "shared.reject") }}</n-button>
              </n-space>
            </n-space>
          </n-list-item>
        </n-list>
        <template v-else-if="items.length">
          <n-select v-model:value="selected" multiple filterable :max-tag-count="4" :options="options" :aria-label="t('shared.choose')" :placeholder="t('shared.choose')" />
          <n-text depth="3">{{ t("shared.ask_hint") }}</n-text>
        </template>
        <n-button v-if="next" size="small" secondary :loading="loading" @click="load(true)">{{ t("ai.review.more") }}</n-button>
      </n-space>
    </n-card>
    <n-card v-if="!admin && items.length" class="mt-md"><TenantCompletionPanel :enabled="enabled" :shared-sources="selected" /></n-card>
  </div>
</template>
<script setup lang="ts">
import {computed,onUnmounted,ref,watch} from "vue";
import {getBillingOverview} from "@/api/billing";
import {listShares,reviewShare,type ShareInfo} from "@/api/shared-knowledge";
import {saveError} from "@/composables/autosave";
import {useI18n} from "@/i18n";
import TenantCompletionPanel from "../billing/TenantCompletionPanel.vue";
const props=defineProps<{admin?:boolean}>();const {t}=useI18n();
const items=ref<ShareInfo[]>([]),selected=ref<string[]>([]),next=ref(""),error=ref("");
const filter=ref("pending");
const loading=ref(false),saving=ref(false),enabled=ref(false);
const options=computed(()=>items.value.map(v=>({label:v.name,value:v.id,disabled:selected.value.length>=8 && !selected.value.includes(v.id)})));
let controller=new AbortController();
function report(e:unknown){error.value=(e as {response?:{data?:{message?:string}}})?.response?.data?.message || saveError(e)}
async function load(append:boolean){
  controller.abort();controller=new AbortController();const signal=controller.signal;
  loading.value=true;error.value="";
  try{
    const [page,account]=await Promise.all([listShares(!!props.admin,append?next.value:"",signal,props.admin?filter.value:undefined),props.admin?null:getBillingOverview()]);
    if(signal.aborted)return;
    items.value=append?[...items.value,...page.items]:page.items;next.value=page.next;
    if(!append)selected.value=selected.value.filter(id=>items.value.some(v=>v.id===id));
    enabled.value=account?.account.ai_enabled===true;
  }catch(e){if(!signal.aborted)report(e)}finally{if(!signal.aborted)loading.value=false}
}
async function review(item:ShareInfo,approve:boolean){if(saving.value)return;saving.value=true;
  const signal=controller.signal;try{await reviewShare(item.id,approve,signal);if(!signal.aborted)await load(false)}catch(e){if(!signal.aborted)report(e)}finally{saving.value=false}}
watch(()=>props.admin,()=>{selected.value=[];items.value=[];next.value="";void load(false)},{immediate:true});
onUnmounted(()=>controller.abort());
</script>
<style scoped>
.page-title{font-size:20px;font-weight:650;color:var(--sb-text)}
</style>
