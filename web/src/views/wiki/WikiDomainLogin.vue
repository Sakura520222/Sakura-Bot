<template>
  <n-space v-if="state.enabled && state.slug===slug" align="center" size="small">
    <n-button secondary size="small" :loading="busy" @click="changeSession">{{t(state.authenticated?'domain.logout':'domain.login')}}</n-button>
    <n-text v-if="error" type="error" role="status">{{t('domain.unavailable')}}</n-text>
  </n-space>
</template>
<script setup lang="ts">
import {onMounted,onUnmounted,ref} from "vue";
import {authorizeLink,domainPost,domainSession,type DomainSession} from "@/api/wiki-domain";
import {useI18n} from "@/i18n";
const props=defineProps<{slug:string}>();
const {t}=useI18n();
const state=ref<DomainSession>({enabled:false}),busy=ref(false),error=ref(false);
let active=true;
async function refresh(){const next=await domainSession(true);if(active)state.value=next;}
async function changeSession(){
  if(busy.value || state.value.slug!==props.slug)return;
  busy.value=true;error.value=false;
  try{
    if(state.value.authenticated){await domainPost("logout");location.replace("/w/"+props.slug);return;}
    const result=await domainPost("start");
    const next=authorizeLink(result.location,location.hostname);
    if(!next)throw new Error();
    location.assign(next);
  }catch{error.value=true;}finally{busy.value=false;}
}
onMounted(()=>{void refresh();window.addEventListener("focus",refresh);});
onUnmounted(()=>{active=false;window.removeEventListener("focus",refresh);});
</script>
