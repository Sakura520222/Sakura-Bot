<template>
  <main class="domain-page"><n-card :title="t('domain.login')">
    <n-alert v-if="error" type="error" role="alert">{{t('domain.receive_error')}}</n-alert>
    <n-spin v-else size="small" :description="t('domain.exchanging')"/>
  </n-card></main>
</template>
<script setup lang="ts">
import {onMounted,onUnmounted,ref} from "vue";
import {domainPost,readerReturn,takeReceiveCode} from "@/api/wiki-domain";
import {useI18n} from "@/i18n";
const {t}=useI18n(),error=ref(false);
let active=true;
onMounted(async()=>{
  const code=takeReceiveCode();
  if(!code){error.value=true;return;}
  try{
    const result=await domainPost("exchange",{code});
    const next=readerReturn(result.location);
    if(!next)throw new Error();
    if(active)location.replace(next);
  }catch{error.value=true;}
});
onUnmounted(()=>{active=false;});
</script>
<style scoped>.domain-page{max-width:32rem;margin:clamp(2rem,10vh,7rem) auto;padding:0 1rem}</style>
