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
        <n-alert v-if="error || walletError" type="error" role="alert">{{ error || walletError }}</n-alert>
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
          <n-select v-model:value="selected" multiple filterable :disabled="catalogInvalidated" :max-tag-count="4" :options="options" :aria-label="t('shared.choose')" :placeholder="t('shared.choose')" />
          <n-text depth="3">{{ t("shared.ask_hint") }}</n-text>
        </template>
        <n-button v-if="next && !catalogInvalidated" size="small" secondary :loading="loading" @click="load(true)">{{ t("ai.review.more") }}</n-button>
      </n-space>
    </n-card>
    <n-card v-if="!admin && items.length" class="mt-md">
      <TenantCompletionPanel :key="scope" :enabled="enabled" :shared-sources="currentSources" @sources-changed="refreshSources" />
    </n-card>
  </div>
</template>
<script setup lang="ts">
import {computed,onUnmounted,ref,watch} from "vue";
import {useAuthSession} from "@/api/auth";
import {getBillingOverview} from "@/api/billing";
import {listShares,reviewShare,type ShareInfo} from "@/api/shared-knowledge";
import {saveError} from "@/composables/autosave";
import {useI18n} from "@/i18n";
import TenantCompletionPanel from "../billing/TenantCompletionPanel.vue";
const props=defineProps<{admin?:boolean}>();const {t}=useI18n();
const { session } = useAuthSession();
const scope = computed(() => {
  const auth = session.value;
  return auth?.authenticated ? JSON.stringify([auth.user_id, auth.tenant_id, auth.roles]) : "";
});
const items=ref<ShareInfo[]>([]),selected=ref<string[]>([]),next=ref(""),error=ref("");
const walletError = ref("");
const catalogInvalidated = ref(false);
const currentSources = computed(() => catalogInvalidated.value ? [] : selected.value);
const filter=ref("pending");
const loading=ref(false),saving=ref(false),enabled=ref(false);
const options=computed(()=>items.value.map(v=>({label:v.name,value:v.id,disabled:selected.value.length>=8 && !selected.value.includes(v.id)})));
let controller=new AbortController();
let walletVersion = 0;
function problem(error: unknown) {
  return (error as { response?: { data?: { message?: string } } })?.response?.data?.message || saveError(error);
}
async function loadWallet() {
  const version = ++walletVersion;
  const requestedScope = scope.value;
  const current = () => version === walletVersion && !props.admin && scope.value === requestedScope;
  walletError.value = "";
  try {
    const value = await getBillingOverview();
    if (current()) enabled.value = value.account.ai_enabled === true;
  } catch (e) {
    if (current()) {
      enabled.value = false;
      walletError.value = problem(e);
    }
  }
}
async function load(append: boolean, refreshWallet = !append) {
  if (!scope.value) return;
  controller.abort();
  const request = new AbortController();
  controller = request;
  const requestedScope = scope.value;
  const admin = !!props.admin;
  const current = () => !request.signal.aborted && scope.value === requestedScope && !!props.admin === admin;
  loading.value = true;
  error.value = "";
  if (!admin && refreshWallet) void loadWallet();
  try {
    const page = await listShares(admin, append ? next.value : "", request.signal, admin ? filter.value : undefined);
    if (!current()) return;
    items.value = append ? [...items.value, ...page.items] : page.items;
    next.value = page.next;
    if (!append) {
      const visible = new Set(items.value.map(item => item.id));
      selected.value = selected.value.filter(id => visible.has(id));
      catalogInvalidated.value = false;
    }
  } catch (e) {
    if (current()) error.value = problem(e);
  } finally {
    if (current()) loading.value = false;
  }
}
function refreshSources() {
  if (props.admin) return;
  catalogInvalidated.value = true;
  void load(false, false);
}
async function review(item:ShareInfo,approve:boolean){if(saving.value)return;saving.value=true;
  const signal=controller.signal;try{await reviewShare(item.id,approve,signal);if(!signal.aborted)await load(false)}catch(e){if(!signal.aborted)error.value=problem(e)}finally{saving.value=false}}
watch([() => props.admin, scope], () => {
  controller.abort();
  walletVersion++;
  selected.value = [];
  items.value = [];
  next.value = "";
  enabled.value = false;
  loading.value = false;
  error.value = "";
  walletError.value = "";
  catalogInvalidated.value = false;
  void load(false);
}, { immediate: true });
onUnmounted(() => {
  controller.abort();
  walletVersion++;
});
</script>
<style scoped>
.page-title{font-size:20px;font-weight:650;color:var(--sb-text)}
</style>
