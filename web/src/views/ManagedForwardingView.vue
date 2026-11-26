<template>
  <div class="page">
    <header class="page-header"><h2 class="page-title">{{ t("platform.nav.forwarding") }}</h2></header>
    <n-alert v-if="error" class="mt-md" type="error">{{ t(error) }}</n-alert>
    <n-card class="mt-md">
      <n-space align="center" justify="space-between">
        <n-select v-model:value="community" :options="communities.map(c => ({ label: c.name, value: c.id }))" :disabled="busy" :placeholder="t('dist.community')" class="community" />
        <n-space><n-button secondary :loading="loading" @click="reload">{{ t("mguard.reload") }}</n-button>
        <n-button type="primary" :disabled="busy || loading || !canCreate" @click="open()">{{ t("dist.new") }}</n-button></n-space>
      </n-space>
      <n-empty v-if="!loading && !rules.length" class="mt-md" :description="t(canCreate ? 'dist.empty' : 'dist.need_channels')" />
      <n-list v-else class="mt-md">
        <n-list-item v-for="r in rules" :key="r.id">
          <strong>{{ r.external_source ? '@' + r.external_source.username : channelName(r.source_asset) }} → {{ channelName(r.target_asset) }}</strong>
          <n-space align="center" class="mt-xs">
            <n-tag size="small">{{ t('dist.'+r.mode) }}</n-tag><n-tag size="small" :type="r.enabled?'success':'default'">{{ t(r.enabled?'dist.active':'dist.paused') }}</n-tag>
            <n-tag v-if="r.reconciliation" size="small" :type="r.reconciliation.state === 'current' ? 'success' : 'warning'"
              :title="new Date(r.reconciliation.checked_at).toLocaleString()">
              {{ t('dist.reconcile.' + r.reconciliation.state) }}
            </n-tag>
            <n-tag v-if="r.target_reconciliation" size="small" :type="r.target_reconciliation.state === 'current' ? 'success' : 'warning'"
              :title="new Date(r.target_reconciliation.checked_at).toLocaleString()">
              {{ t('dist.reconcile.target.' + r.target_reconciliation.state) }}
            </n-tag>
            <n-button size="small" quaternary @click="open(r)">{{ t("dist.edit") }}</n-button>
            <n-button size="small" quaternary @click="history(r)">{{ t("dist.deliveries") }}</n-button>
            <n-button v-if="r.enabled && (r.reconciliation || r.target_reconciliation)" size="small" quaternary :disabled="busy" @click="scheduleReconciliation(r)">
              {{ t("dist.reconcile.schedule") }}
            </n-button>
            <n-popconfirm v-if="mayDelete" @positive-click="remove(r)"><template #trigger><n-button size="small" quaternary type="error" :disabled="busy">{{ t("dist.remove") }}</n-button></template>{{ t("dist.remove_hint") }}</n-popconfirm>
          </n-space>
        </n-list-item>
      </n-list>
    </n-card>
    <n-modal v-model:show="editing" preset="card" class="modal-responsive" :title="t('dist.rule')" :closable="!busy" :mask-closable="!busy" :close-on-esc="!busy">
      <n-form label-placement="top" :disabled="busy">
        <n-form-item :label="t('dist.source')">
          <n-select :value="draft.external_source ? externalValue : draft.source_asset || null" :options="sourceOptions" :disabled="!!draft.id" @update:value="selectSource" />
        </n-form-item>
        <template v-if="draft.external_source">
          <n-form-item :label="t('dist.external_channel')">
            <n-input v-model:value="draft.external_source.username" placeholder="@channel" maxlength="75" :disabled="!!draft.id" />
          </n-form-item>
          <n-form-item :label="t('dist.external_userbot')">
            <n-select v-model:value="draft.external_source.userbot_id" :options="collectorOptions" :disabled="!!draft.id" :placeholder="t('dist.external_userbot')" />
          </n-form-item>
          <n-text v-if="!draft.id && !collectors.length" depth="2">{{ t('dist.external_bind') }}</n-text>
          <n-text v-if="draft.mode === 'native'" depth="2">{{ t('dist.native_target_hint') }}</n-text>
          <n-text v-else-if="!externalMediaReady" depth="2">{{ t('dist.external_media_storage') }}</n-text>
        </template>
        <n-form-item :label="t('dist.target')"><n-select v-model:value="draft.target_asset" :options="channelOptions.filter(o=>o.value!==draft.source_asset)" :disabled="!!draft.id"/></n-form-item>
        <n-form-item :label="t('dist.mode')"><n-select v-model:value="draft.mode" :options="modeOptions" :disabled="!!draft.id"/></n-form-item>
        <template v-if="draft.mode==='smart' && mayPay && draft.enabled">
          <n-form-item :label="t('dist.instruction')"><n-input v-model:value="smart.instruction" type="textarea" maxlength="512" show-count /></n-form-item>
          <n-form-item :label="t('dist.daily_limit')"><n-input-number v-model:value="smart.daily_limit" :min="1" :max="1000" :precision="0"/></n-form-item>
          <n-form-item :label="t('dist.model_source')"><n-select v-model:value="smart.credential_id" :options="credentialOptions"/></n-form-item>
          <n-form-item v-if="smart.credential_id" :label="t('dist.byok_model')"><n-input v-model:value="smart.model" maxlength="128"/></n-form-item>
          <n-text v-else depth="2">{{ quote }}</n-text>
          <n-form-item :label="t('dist.payer')+' · '+session?.tenant_id"><n-checkbox v-model:checked="consent" :disabled="!modelReady">{{ t('dist.consent') }}</n-checkbox></n-form-item>
        </template>
        <n-form-item :label="t('dist.on_delete')"><n-select v-model:value="draft.delete_policy" :options="choices(['mark','delete','keep'])"/></n-form-item>
        <n-space><n-checkbox v-model:checked="draft.sync_edits">{{ t("dist.sync_edits") }}</n-checkbox><n-checkbox v-model:checked="draft.enabled">{{ t("dist.enable") }}</n-checkbox></n-space>
      </n-form>
      <n-alert v-if="error" class="mt-md" type="error">{{ t(error) }}</n-alert>
      <template #footer><n-space justify="end"><n-button :disabled="busy" @click="editing=false">{{ t("onboarding.close") }}</n-button><n-button type="primary" :loading="busy" :disabled="!valid" @click="save">{{ t("mguard.save") }}</n-button></n-space></template>
    </n-modal>
    <n-modal v-model:show="viewing" preset="card" class="modal-responsive" :title="t('dist.deliveries')">
      <n-space justify="end"><n-button secondary size="small" :loading="loading" @click="selected && history(selected)">{{ t("mguard.reload") }}</n-button></n-space>
      <n-alert v-if="error" type="error">{{ t(error) }}</n-alert>
      <n-text v-if="usage" depth="2">{{ t('dist.total_usage',{calls:usage.calls,input:usage.input_tokens,output:usage.output_tokens,cost:formatMicrosUSD(usage.cost_micros)}) }}</n-text>
      <n-empty v-if="!items.length && !loading" :description="t('mguard.empty')" />
      <n-list v-else><n-list-item v-for="m in items" :key="m.id">
        <n-space align="center"><strong>#{{ m.source_message_id }} → {{ m.target_message_id ? '#'+m.target_message_id : '—' }}</strong><n-tag size="small">{{ t('dist.state.'+m.status) }}</n-tag></n-space>
        <n-text v-if="m.reason" depth="3">{{ t('dist.reason.'+m.reason) }}</n-text>
        <n-button v-if="['blocked','failed'].includes(m.status) && !['protected_content','external_media_unsupported','external_media_too_large','album_already_dispatched','smart_result_unconfirmed','smart_output_invalid','native_edit_unsupported'].includes(m.reason) && selected?.enabled" size="tiny" secondary :disabled="busy" @click="retry(m)">{{ t("webhook.retry") }}</n-button>
      </n-list-item></n-list>
    </n-modal>
  </div>
</template>
<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { isAxiosError } from "axios";
import { useMessage } from "naive-ui";
import api from "@/api/client";
import { useAuthSession } from "@/api/auth";
import { listCommunities, listManagedChats, type Community, type ManagedChat } from "@/api/onboarding";
import { useI18n } from "@/i18n";
import {getPlatformModelPrice, listBYOKCredentials,formatMicrosUSD,type PlatformModelPrice,type BYOKCredentialItem} from "@/api/billing";
import { hostedBots, type HostedBot } from "@/api/hosted-userbots";
interface SmartPolicy {model:string;price_version:string;credential_id:string;instruction:string;daily_limit:number|null}
interface ExternalSource { username: string; userbot_id: string }
interface Rule {
  id: string;
  revision: number;
  source_asset: string;
  external_source?: ExternalSource;
  target_asset: string;
  mode: string;
  delete_policy: string;
  sync_edits: boolean;
  enabled: boolean;
  smart?:SmartPolicy;
  reconciliation?: { state: string; checked_at: number };
  target_reconciliation?: { state: string; checked_at: number };
}

interface Mapping {
  id: string;
  source_message_id: number;
  target_message_id: number;
  status: string;
  reason: string;
}

const { t } = useI18n();
const messages = useMessage();
const { session } = useAuthSession();
const communities = ref<Community[]>([]);
const community = ref("");
const roles = ref<Record<string, string>>({});
const channels = ref<ManagedChat[]>([]);
const externalReady = ref(false);
const externalMediaReady = ref(false);
const externalNativeReady = ref(false);
const collectors = ref<HostedBot[]>([]);
const rules = ref<Rule[]>([]);
const editing = ref(false);
const viewing = ref(false);
const busy = ref(false);
const loading = ref(false);
const error = ref("");
const selected = ref<Rule | null>(null);
const items = ref<Mapping[]>([]);
const usage=ref<{calls:number;input_tokens:number;output_tokens:number;cost_micros:number}|null>(null);
let sequence = 0;

function defaults(): Rule {
  return {
    id: "", revision: 0, source_asset: "", target_asset: "",
    mode: "copy", delete_policy: "mark", sync_edits: true, enabled: false,
  };
}

const draft = ref<Rule>(defaults());
const smartDefaults=():SmartPolicy=>({model:"",price_version:"",credential_id:"",instruction:"",daily_limit:10});
const smart=ref<SmartPolicy>(smartDefaults());
const consent=ref(false);
const mayPay=computed(()=>session.value?.roles?.includes("tenant_owner"));
const price=ref<PlatformModelPrice|null>(null);
const credentials=ref<BYOKCredentialItem[]>([]);
const credentialOptions=computed(()=>[{label:t("dist.platform_model"),value:""},...credentials.value.map(c=>({label:c.name,value:c.id}))]);
const modelReady=computed(()=>smart.value.credential_id
  ? !!smart.value.model.trim() && credentials.value.some(c=>c.id===smart.value.credential_id)
  : !!price.value);
const quote=computed(()=>{
  const p=price.value;
  if(!p)return t("dist.no_price");
  return [p.model,t("dist.input_price")+" "+formatMicrosUSD(p.input_micros_per_1m),
    t("dist.output_price")+" "+formatMicrosUSD(p.output_micros_per_1m),
    t("ai.pricing.cache_read")+" "+formatMicrosUSD(p.cache_read_micros_per_1m || Math.floor(p.input_micros_per_1m/4)),
    t("ai.pricing.cache_write")+" "+formatMicrosUSD(p.cache_write_micros_per_1m || p.input_micros_per_1m),
    t("ai.pricing.reasoning")+" "+formatMicrosUSD(p.reasoning_micros_per_1m || p.output_micros_per_1m)].join(" · ");
});
watch([smart,draft,price],()=>{consent.value=false},{deep:true,flush:"sync"});
const base = computed(() => "/v1/communities/" + encodeURIComponent(community.value) + "/forwarding/rules");
const mayDelete = computed(() =>
  session.value?.roles?.some(role => role === "tenant_owner" || role === "tenant_admin")
  || roles.value[community.value] === "community_admin");
const channelOptions = computed(() => channels.value.map(c => ({
  label: c.title || String(c.telegram_chat_id), value: c.id,
})));
const channelName = (id: string) => channelOptions.value.find(c => c.value === id)?.label ?? id;
const externalValue = "external-public-channel";
const canCreate = computed(() => channels.value.length >= (externalReady.value ? 1 : 2));
const sourceOptions = computed(() => externalReady.value || draft.value.external_source
  ? [...channelOptions.value, { label: t("dist.external_option"), value: externalValue }]
  : channelOptions.value);
const collectorOptions = computed(() => {
  const options = collectors.value.map(c => ({ label: c.telegram_id || t("dist.external_userbot"), value: c.id }));
  const current = draft.value.id && draft.value.external_source?.userbot_id;
  if (current && !options.some(c => c.value === current)) options.push({ label: t("dist.external_userbot"), value: current });
  return options;
});
const modeOptions = computed(() => {
  const native = !draft.value.external_source || externalNativeReady.value || draft.value.mode === "native";
  const modes = native ? ["copy", "native"] : ["copy"];
  if (mayPay.value || draft.value.mode === "smart") modes.push("smart");
  return choices(modes);
});
const valid = computed(() => !!draft.value.target_asset
  && (draft.value.external_source
    ? !!draft.value.external_source.username.trim() && !!draft.value.external_source.userbot_id
    : !!draft.value.source_asset && draft.value.source_asset !== draft.value.target_asset)
  && (draft.value.mode!=="smart" || !draft.value.enabled || (mayPay.value && consent.value && smart.value.instruction.trim() && smart.value.daily_limit && modelReady.value)));
const choices = (keys: string[]) => keys.map(value => ({ label: t("dist." + value), value }));

function selectSource(value: string) {
  draft.value.source_asset = value === externalValue ? "" : value;
  if (value === externalValue) {
    draft.value.external_source ??= { username: "", userbot_id: collectors.value.length === 1 ? collectors.value[0].id : "" };
    if (draft.value.mode === "native" && !externalNativeReady.value) draft.value.mode = "copy";
  } else {
    draft.value.external_source = undefined;
    if (value === draft.value.target_asset) draft.value.target_asset = "";
  }
}

function problem(e: unknown) {
  const code = isAxiosError(e) ? e.response?.data?.code : "";
  const messages: Record<string, string> = {
    DISTRIBUTION_CYCLE: "dist.cycle",
    DISTRIBUTION_CONFLICT: "mguard.conflict",
    DISTRIBUTION_PROTECTED: "dist.reason.protected_content",
    DISTRIBUTION_RIGHTS: "dist.reason.bot_rights",
    DISTRIBUTION_NATIVE_RIGHTS: "dist.native_target_hint",
    DISTRIBUTION_QUOTA: "dist.quota",
    DISTRIBUTION_USERBOT_REQUIRED: "dist.external_bind",
    MAIN_WEBHOOK_REQUIRED: "dist.sender_offline",
    FORBIDDEN: "dist.permission",
    SMART_AUTHORIZATION:"dist.reason.smart_authorization",
  };
  error.value = messages[code] || "mguard.error";
}

async function reload() {
  if (!community.value) return;
  const key = ++sequence;
  loading.value = true;
  error.value = "";
  try {
    const [assets, res] = await Promise.all([
      listManagedChats(community.value, new AbortController().signal),
      api.get(base.value),
    ]);
    if (key !== sequence) return;
    channels.value = assets.filter(c => c.chat_type === "channel");
    rules.value = res.data.data.items;
    externalReady.value = res.data.data.external_source_ready === true;
    externalMediaReady.value = res.data.data.external_media_ready === true;
    externalNativeReady.value = res.data.data.external_native_ready === true;
  } catch (e) {
    if (key === sequence) problem(e);
  } finally {
    if (key === sequence) loading.value = false;
  }
}

onMounted(async () => {
  try {
    const data = await listCommunities();
    communities.value = data.items;
    roles.value = data.community_roles ?? {};
    community.value = data.items[0]?.id ?? "";
  } catch (e) {
    problem(e);
  }
});

watch(community, () => {
  editing.value = false;
  viewing.value = false;
  channels.value = [];
  externalReady.value = false;
  externalMediaReady.value = false;
  externalNativeReady.value = false;
  rules.value = [];
  void reload();
});

async function open(rule?: Rule) {
  draft.value = rule ? { ...rule, external_source: rule.external_source && { username: rule.external_source.username, userbot_id: rule.external_source.userbot_id } } : defaults();
  collectors.value = [];
  if (!rule && externalReady.value && channels.value.length === 1) selectSource(externalValue);
  smart.value={...smartDefaults(),...rule?.smart};
  consent.value=false;
  error.value = "";
  editing.value = true;
  const key=sequence;
  const loadCollectors = externalReady.value ? hostedBots().then(result => {
    if (key !== sequence || !editing.value) return;
    collectors.value = (result.items ?? []).filter(c => c.owned && c.state === "ready");
    const source = draft.value.external_source;
    if (!draft.value.id && source && !source.userbot_id && collectors.value.length === 1) source.userbot_id = collectors.value[0].id;
  }).catch(() => {}) : Promise.resolve();
  if(!mayPay.value){await loadCollectors;return;}
  price.value=null;
  credentials.value=[];
  const [p,creds]=await Promise.allSettled([getPlatformModelPrice(),listBYOKCredentials()]);
  if(key!==sequence || !editing.value)return;
  if(p.status==="fulfilled")price.value=p.value;
  if(creds.status==="fulfilled")credentials.value=creds.value.items.filter(c=>c.enabled);
  await loadCollectors;
}

async function save() {
  if (!valid.value || busy.value) return;
  busy.value = true;
  error.value = "";
  const { id, revision, source_asset, external_source, target_asset, mode, delete_policy, sync_edits, enabled } = draft.value;
  const policy=mode==="smart" && enabled ? {...smart.value,model:smart.value.credential_id?smart.value.model:price.value?.model,price_version:smart.value.credential_id?"":price.value?.price_version} : undefined;
  const body = { revision, source_asset, external_source, target_asset, mode, delete_policy, sync_edits, enabled,smart:policy,consent:!!policy && consent.value };
  try {
    if (id) await api.put(base.value + "/" + id, body);
    else await api.post(base.value, body);
    editing.value = false;
    await reload();
  } catch (e) {
    problem(e);
  } finally {
    busy.value = false;
  }
}

async function remove(rule: Rule) {
  busy.value = true;
  error.value = "";
  try {
    await api.delete(base.value + "/" + rule.id, { params: { revision: rule.revision } });
    await reload();
  } catch (e) {
    problem(e);
  } finally {
    busy.value = false;
  }
}

async function history(rule: Rule) {
  const key = ++sequence;
  selected.value = rule;
  usage.value=null;
  viewing.value = true;
  items.value = [];
  loading.value = true;
  error.value = "";
  try {
    const res = await api.get(base.value + "/" + rule.id + "/deliveries",{params:{usage:rule.mode==="smart" && mayPay.value}});
    if (key === sequence) {items.value = res.data.data.items;usage.value=res.data.data.usage ?? null}
  } catch (e) {
    if (key === sequence) problem(e);
  } finally {
    if (key === sequence) loading.value = false;
  }
}

async function retry(mapping: Mapping) {
  if (!selected.value || busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await api.post(base.value + "/" + selected.value.id + "/deliveries/" + mapping.id + "/retry");
    await history(selected.value);
  } catch (e) {
    problem(e);
  } finally {
    busy.value = false;
  }
}

async function scheduleReconciliation(rule: Rule) {
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await api.post(base.value + "/" + encodeURIComponent(rule.id) + "/reconcile");
    messages.success(t("dist.reconcile.scheduled"));
    await reload();
  } catch (e) {
    problem(e);
  } finally {
    busy.value = false;
  }
}
</script>
<style scoped>.community{min-width:12rem;max-width:100%}.n-list{max-height:55vh;overflow:auto}strong{overflow-wrap:anywhere}</style>
