<template>
  <div class="page">
    <header class="page-header"><h2 class="page-title">{{ t("support.title") }}</h2></header>
    <n-card :title="t('support.new')" class="mt-md">
      <n-form label-placement="top" :disabled="busy" @submit.prevent="create">
        <n-form-item :label="t('support.scope')"><n-input v-model:value="scope" :placeholder="t('support.scope_hint')" :maxlength="150" /></n-form-item>
        <n-form-item :label="t('support.reason')"><n-input v-model:value="reason" type="textarea" :rows="2" :maxlength="512" show-count /></n-form-item>
        <n-form-item :label="t('support.duration')"><n-input-number v-model:value="minutes" :min="1" :max="60" :precision="0" /></n-form-item>
        <n-alert v-if="error" type="error" class="mb-md">{{ t(error) }}</n-alert>
        <n-button type="primary" attr-type="submit" :loading="busy" :disabled="!valid">{{ t("support.request") }}</n-button>
      </n-form>
    </n-card>
    <n-card class="mt-md"><SupportTickets view="operator" :revision="revision" /></n-card>
    <n-card v-if="session?.is_platform_owner" class="mt-md" :title="t('support.seats')">
      <n-text depth="3">{{ t("support.seat_hint") }}</n-text>
      <n-space class="mt-md" align="center">
        <n-input v-model:value="username" :placeholder="t('team.username')" :maxlength="64" />
        <n-button secondary :disabled="!username.trim()||seatBusy" @click="assign(username,true)">{{ t("support.assign") }}</n-button>
      </n-space>
      <n-alert v-if="seatError" type="error">{{ t(seatError) }}</n-alert>
      <n-list v-if="seats.length">
        <n-list-item v-for="seat in seats" :key="seat.username">
          <n-space align="center" justify="space-between">
            <n-text>{{seat.username}} · {{ t(seat.active ? "support.enabled" : "support.revoked") }}</n-text>
            <n-button v-if="seat.active" quaternary type="error" size="small" :disabled="seatBusy" @click="assign(seat.username,false)">{{ t("support.revoke") }}</n-button>
          </n-space>
        </n-list-item>
      </n-list>
    </n-card>
  </div>
</template>
<script setup lang="ts">
import {computed,onMounted,ref} from "vue";
import SupportTickets from "@/components/SupportTickets.vue";
import {useI18n} from "@/i18n";
import {useAuthSession} from "@/api/auth";
import {createSupport,parseScope,listSeats,saveSeat,supportError,type SupportSeat} from "@/api/break-glass";

const {t}=useI18n();
const {session}=useAuthSession();
const scope=ref(""),reason=ref(""),minutes=ref<number|null>(15);
const revision=ref(0),busy=ref(false),error=ref("");
const username=ref(""),seats=ref<SupportSeat[]>([]),seatBusy=ref(false),seatError=ref("");
const valid=computed(()=>!!parseScope(scope.value)&&reason.value.trim().length>=6&&!!minutes.value&&minutes.value>=1&&minutes.value<=60);
async function create(){
  if(!valid.value||busy.value||!minutes.value)return;
  busy.value=true;error.value="";
  try{await createSupport(scope.value,reason.value,minutes.value);reason.value="";revision.value++;}
  catch(e){error.value=supportError(e);}
  finally{busy.value=false;}
}
async function assign(name:string,on:boolean){
  if(seatBusy.value)return;
  seatBusy.value=true;seatError.value="";
  try{await saveSeat(name.trim(),on);seats.value=await listSeats();username.value="";}
  catch(e){seatError.value=supportError(e);}
  finally{seatBusy.value=false;}
}
onMounted(async()=>{if(session.value?.is_platform_owner){try{seats.value=await listSeats();}catch(e){seatError.value=supportError(e);}}});
</script>
