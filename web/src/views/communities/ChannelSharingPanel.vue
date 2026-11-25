<template>
  <n-space vertical>
    <n-skeleton v-if="loading" text :repeat="2" />
    <n-alert v-if="error" type="error">{{ error }}</n-alert>
    <n-button v-if="error" size="small" secondary @click="load">{{ t("ai.completion.reload") }}</n-button>
    <template v-if="state">
      <n-text>{{ t("shared.disclosure") }}</n-text>
      <n-text depth="3">{{ t("shared.status") }} · {{ t("shared."+(state.state || "off")) }}</n-text>
      <template v-if="active">
        <n-text>{{ state.name }} · {{ t("shared.indexed",{count:state.indexed,bytes:state.indexed_bytes}) }}</n-text>
        <n-text depth="3">{{ t("shared.capacity",{count:state.limits.max_items,bytes:state.limits.max_bytes,skipped:state.skipped}) }}</n-text>
        <n-text depth="3">{{ t("shared.usage",{count:state.indexed_attempts_today,max:state.limits.daily_posts,bytes:state.input_bytes_today,limit:state.limits.daily_bytes}) }}</n-text>
        <n-button size="small" secondary :loading="saving" @click="save(false)">{{ t("shared.withdraw") }}</n-button>
      </template>
      <template v-else>
        <n-form-item :label="t('shared.name')"><n-input v-model:value="label" :maxlength="100" :disabled="saving" /></n-form-item>
        <n-button type="primary" size="small" :disabled="!state.ready || !archived || !label.trim()" :loading="saving" @click="save(true)">{{ t("shared.request") }}</n-button>
        <n-text v-if="!state.ready || !archived" depth="3">{{ t("shared.requires") }}</n-text>
      </template>
    </template>
  </n-space>
</template>
<script setup lang="ts">
import { computed,onMounted,onUnmounted,ref } from "vue";
import { shareConsent,shareState,type ShareOwnerState } from "@/api/shared-knowledge";
import {useI18n} from "@/i18n";
import { saveError } from "@/composables/autosave";
const props=defineProps<{community:string;asset:string;archived:boolean}>();
const {t}=useI18n();const controller=new AbortController();
const state=ref<ShareOwnerState|null>(null),label=ref(""),error=ref(""),loading=ref(false),saving=ref(false);
const active=computed(()=>["pending","approved"].includes(state.value?.state || ""));
function report(e:unknown){if(!controller.signal.aborted)error.value=(e as {response?:{data?:{message?:string}}})?.response?.data?.message || saveError(e)}
async function load(){loading.value=true;error.value="";try{state.value=await shareState(props.community,props.asset,controller.signal);label.value=state.value.name}catch(e){report(e)}finally{loading.value=false}}
async function save(enabled:boolean){if(!state.value||saving.value)return;saving.value=true;error.value="";
  try{state.value=await shareConsent(props.community,props.asset,enabled,label.value.trim(),state.value.id,controller.signal)}catch(e){report(e)}finally{saving.value=false}}
onMounted(load);onUnmounted(()=>controller.abort());
</script>
