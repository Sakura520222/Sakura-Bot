<template>
  <n-card v-if="status || error" size="small" :title="t('domain.settings')">
    <n-space vertical>
      <n-alert v-if="error" type="error" role="status">{{t('domain.settings_error')}}</n-alert>
      <template v-if="status?.available">
        <n-text v-if="status.bound">{{t('domain.verified')}} · <a :href="'https://'+status.bound.host+'/w/'+space.slug" rel="noopener noreferrer" target="_blank">{{status.bound.host}}</a> · {{date(status.bound.verified_at)}}</n-text>
        <n-form label-placement="top" @submit.prevent="request">
          <n-form-item :label="t('domain.host')"><n-input v-model:value="host" placeholder="wiki.example.com" :maxlength="253"/></n-form-item>
          <n-button attr-type="submit" secondary :disabled="busy || !domainHost(normalized)" :loading="busy">{{t('domain.request')}}</n-button>
        </n-form>
        <template v-if="status.pending && status.record && status.value">
          <n-text>{{t('domain.dns',{host:status.pending})}}</n-text>
          <n-form-item :label="t('domain.record')"><n-input :value="status.record" readonly/></n-form-item>
          <n-form-item :label="t('domain.value')"><n-input :value="status.value" readonly/></n-form-item>
          <n-text depth="3" v-if="status.expires_at">{{t('domain.until')}} {{date(status.expires_at)}}</n-text>
          <n-space><n-button type="primary" :loading="busy" @click="mutate('post',{})">{{t('domain.verify')}}</n-button></n-space>
        </template>
        <n-space v-if="status.bound || status.pending"><n-popconfirm @positive-click="mutate('delete',{})">
          <template #trigger><n-button type="error" tertiary size="small" :disabled="busy">{{t('domain.remove')}}</n-button></template>
          {{t('domain.remove_confirm')}}
        </n-popconfirm></n-space>
      </template>
      <n-text v-else-if="status && !error" depth="3">{{t('domain.disabled')}}</n-text>
    </n-space>
  </n-card>
</template>
<script setup lang="ts">
import {computed,ref,watch} from "vue";
import {domainHost} from "@/api/wiki-domain";
import {spaceGet,spaceWrite,type WikiSpace} from "@/api/wiki-spaces";
import {useI18n} from "@/i18n";
const props=defineProps<{cid:string;base:string;space:WikiSpace}>();
interface Status{available:boolean;bound?:{host:string;verified_at:number};pending?:string;record?:string;value?:string;expires_at?:number}
const {t}=useI18n();
const host=ref(""),status=ref<Status>(),busy=ref(false),error=ref(false);
const normalized=computed(()=>host.value.trim().toLowerCase());
const date=(v:number)=>new Date(v>1e12?v:v*1000).toLocaleString();
let generation=0;
watch(()=>[props.cid,props.base],async()=>{
  const seq=++generation;status.value=undefined;host.value="";busy.value=false;error.value=false;
  try{const v=await spaceGet<Status>(props.base+"/domain");if(seq===generation)status.value=v;}
  catch{if(seq===generation)error.value=true;}
},{immediate:true});
async function mutate(method:"post"|"put"|"delete",body:object){
  if(busy.value)return;const seq=generation;
  busy.value=true;error.value=false;
  try{const v=await spaceWrite<Status>(method,props.base+"/domain",body);if(seq===generation){status.value=v;host.value="";}}
  catch{if(seq===generation)error.value=true;}finally{if(seq===generation)busy.value=false;}
}
function request(){if(domainHost(normalized.value))void mutate("put",{host:normalized.value});}
</script>
