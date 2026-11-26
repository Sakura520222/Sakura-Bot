<template>
  <main class="domain-page">
    <n-card :title="t('domain.authorize')">
      <n-space vertical size="large">
        <n-alert v-if="!valid || error" type="error" role="status">{{t('domain.flow_error')}}</n-alert>
        <template v-if="valid">
          <n-text>{{t('domain.allow_host')}}</n-text>
          <strong class="domain-host">{{host}}</strong>
          <n-text v-if="session?.authenticated" depth="3">{{t('domain.account',{user:session.username||session.display_name||''})}}</n-text>
          <n-button v-if="session?.authenticated" type="primary" :loading="busy" @click="approve">{{t('domain.confirm')}}</n-button>
          <template v-else-if="session">
            <n-text>{{t('domain.login_help')}}</n-text>
            <n-space align="center"><a href="/login" target="_blank" rel="noopener noreferrer">{{t('domain.open_login')}}</a>
              <n-button secondary size="small" :loading="busy" @click="refresh">{{t('domain.refresh')}}</n-button></n-space>
          </template>
          <n-spin v-else-if="!error" size="small"/>
        </template>
      </n-space>
    </n-card>
  </main>
</template>
<script setup lang="ts">
import {computed,onMounted,onUnmounted,ref} from "vue";
import {useRoute} from "vue-router";
import {fetchSession,type AuthSessionData} from "@/api/auth";
import {domainHost,receiveLink} from "@/api/wiki-domain";
import {useI18n} from "@/i18n";
const {t}=useI18n(),route=useRoute();
const host=computed(()=>typeof route.query.host==="string"?route.query.host:"");
const challenge=computed(()=>typeof route.query.challenge==="string"?route.query.challenge:"");
const valid=computed(()=>domainHost(host.value)&&/^[a-f0-9]{64}$/.test(challenge.value)&&Object.keys(route.query).length===2);
const session=ref<AuthSessionData>(),busy=ref(false),error=ref(false);
let active=true;
async function refresh(){
  if(!valid.value||busy.value)return;
  busy.value=true;error.value=false;
  try{const result=await fetchSession(true);if(active)session.value=result;}
  catch{if(active)error.value=true;}finally{busy.value=false;}
}
async function approve(){
  if(!valid.value||!session.value?.authenticated||busy.value)return;
  const target=host.value,proof=challenge.value;
  busy.value=true;error.value=false;
  try{
    const response=await fetch("/api/v1/wiki-domains/authorize",{method:"POST",credentials:"same-origin",redirect:"error",cache:"no-store",referrerPolicy:"no-referrer",
      headers:{"Content-Type":"application/json","X-CSRF-Token":session.value.csrf_token||""},body:JSON.stringify({host:target,challenge:proof})});
    if(!response.ok)throw new Error();
    const next=receiveLink((await response.json())?.data?.location,target);
    if(!next)throw new Error();
    if(active&&host.value===target&&challenge.value===proof)location.assign(next);
  }catch{error.value=true;}finally{busy.value=false;}
}
onMounted(()=>{void refresh();window.addEventListener("focus",refresh);});
onUnmounted(()=>{active=false;window.removeEventListener("focus",refresh);});
</script>
<style scoped>
.domain-page{max-width:32rem;margin:clamp(2rem,10vh,7rem) auto;padding:0 1rem}
.domain-host{overflow-wrap:anywhere}.domain-page a{color:var(--sb-accent)}
</style>
