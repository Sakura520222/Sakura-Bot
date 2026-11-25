<template>
  <n-card size="small" :title="t('life.title')">
    <template #header-extra><n-button size="small" quaternary :loading="loading" @click="load">{{ t("mguard.reload") }}</n-button></template>
    <n-alert v-if="error" type="error">{{ t(error) }}</n-alert>
    <n-skeleton v-if="!state && loading" text :repeat="2" />
    <n-space v-else-if="state" vertical>
      <n-alert v-if="state.deadline" type="warning">
        {{ t("life.until", { date: date(state.deadline) }) }}
        <p v-if="state.receipt">{{ t("life.reference") }} <code>{{ state.receipt }}</code></p>
        <p v-if="state.reason">{{ t(state.reason==='finance_review'?'life.finance_review':'life.retrying') }}</p>
      </n-alert>
      <template v-if="state.owner">
        <n-text depth="3">{{ t("life.export_hint") }}</n-text>
        <n-space align="center">
          <n-button secondary :disabled="busy || !editable" @click="createExport">{{ t("life.export") }}</n-button>
          <template v-for="job in state.exports ?? []" :key="job.id">
            <n-button v-if="job.state==='ready'" size="small" :disabled="busy" @click="download(job.id)">{{ t("life.download") }}</n-button>
            <n-text v-else>{{ t(job.reason ? 'life.retrying' : 'life.building') }}</n-text>
          </template>
        </n-space>
        <n-divider />
        <n-button v-if="state.status==='cooling' && state.deadline && Date.now()/1000<state.deadline" :disabled="busy" @click="cancelDeletion">{{ t("life.cancel") }}</n-button>
        <template v-else-if="state.status==='active' && !state.reserved">
          <n-text depth="3">{{ t("life.deletion_hint") }}</n-text>
          <n-button secondary type="error" size="small" :disabled="busy" @click="confirming=true">{{ t("life.delete") }}</n-button>
        </template>
        <n-text v-else-if="state.reserved" depth="3">{{ t("life.reserved") }}</n-text>
      </template>
      <n-text v-else depth="3">{{ t("life.owner_only") }}</n-text>
    </n-space>
    <n-modal v-model:show="confirming" preset="card" :title="t('life.delete')" class="modal-responsive" :closable="!busy" :mask-closable="!busy" :close-on-esc="!busy">
      <n-space vertical>
        <n-alert type="warning">{{ t("life.deletion_hint") }}</n-alert>
        <n-text>{{ t("life.confirm", { id: tenantId }) }}</n-text>
        <n-input v-model:value="confirmation" :aria-label="t('life.tenant_id')" />
      </n-space>
      <template #footer><n-space justify="end">
        <n-button :disabled="busy" @click="confirming=false">{{ t("onboarding.close") }}</n-button>
        <n-button type="error" :disabled="confirmation!==tenantId || !tenantId" :loading="busy" @click="requestDeletion">{{ t("life.delete") }}</n-button>
      </n-space></template>
    </n-modal>
  </n-card>
</template>
<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from "vue";
import { isAxiosError } from "axios";
import api from "@/api/client";
import { fetchSession, useAuthSession } from "@/api/auth";
import { useI18n } from "@/i18n";

interface State {
  status: string;
  owner: boolean;
  reserved: boolean;
  receipt?: string;
  deadline?: number;
  reason?: string;
  exports?: Array<{ id: string; state: string; reason?: string }>;
}
const props = defineProps<{ tenantId: string }>();
const { t } = useI18n();
const { session } = useAuthSession();
const base = "/v1/tenant/lifecycle";
const state = ref<State>();
const busy = ref(false), loading = ref(false), error = ref("");
const confirmation = ref(""), confirming = ref(false);
const editable = computed(() => ["active","cooling"].includes(state.value?.status ?? ""));
const date = (seconds: number) => new Date(seconds * 1000).toLocaleString();
let timer: ReturnType<typeof setTimeout> | undefined;
let mounted = true;

async function load() {
  clearTimeout(timer);
  loading.value = true;
  error.value = "";
  try {
    const { data } = await api.get<{data:State}>(base);
    if (!mounted) return;
    state.value = data.data;
    if (state.value.exports?.some(e => e.state === "building" || e.state === "queued")) timer = setTimeout(load, 5000);
  } catch { error.value = "life.error"; }
  finally { loading.value = false; }
}
async function mutate(path: string, body?: unknown) {
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await api.post(base + path, body, { headers: { "X-CSRF-Token": session.value?.csrf_token ?? "" } });
    confirming.value = false;
    confirmation.value = "";
    await load();
    await fetchSession(true);
  } catch(e) {
    error.value = isAxiosError(e) && e.response?.status === 503 ? "life.unavailable" : "life.error";
    confirming.value = false;
  } finally { busy.value = false; }
}
function requestDeletion() {
  if (confirmation.value === props.tenantId) void mutate("/deletion", { confirm_tenant: props.tenantId });
}
function cancelDeletion() { void mutate("/deletion/cancel"); }
function createExport() { void mutate("/exports"); }
async function download(id: string) {
  if (busy.value) return;
  busy.value = true;
  try {
    const { data } = await api.post<{data:{url:string}}>(base + "/exports/" + id + "/ticket", {}, { headers: { "X-CSRF-Token": session.value?.csrf_token ?? "" } });
    const link = new URL(data.data.url, window.location.origin);
    if (link.origin !== window.location.origin) throw new Error("unexpected download origin");
    window.location.assign(link.href);
  } catch { error.value = "life.error"; }
  finally { busy.value = false; }
}
onMounted(load);
onUnmounted(() => { mounted = false; clearTimeout(timer); });
</script>
