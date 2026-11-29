<template>
  <div class="page">
    <header class="page-header"><h2 class="page-title">{{ t("platform.nav.forwarding") }}</h2></header>
    <n-alert v-if="error && !editing" class="mt-md" type="error">{{ t(error) }}</n-alert>
    <n-card class="mt-md">
      <n-space align="center" justify="space-between">
        <n-select v-model:value="community" :options="communities.map(c => ({ label: c.name, value: c.id }))" :disabled="busy" :placeholder="t('dist.community')" class="community" />
        <n-space>
          <n-button secondary :loading="loading" @click="reload">{{ t("mguard.reload") }}</n-button>
          <n-button secondary :disabled="!community || loading || busy" @click="reviewing = true">{{ t("dist.review.queue") }}</n-button>
          <n-button type="primary" :disabled="busy || loading || !canCreate" @click="open()">{{ t("dist.new") }}</n-button>
        </n-space>
      </n-space>
      <n-empty v-if="!loading && !rules.length" class="mt-md" :description="t(canCreate ? 'dist.empty' : 'dist.need_channels')" />
      <n-list v-else class="mt-md">
        <n-list-item v-for="r in rules" :key="r.id">
          <strong>{{ ruleRoute(r) }}</strong>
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
            <n-button size="small" quaternary :disabled="busy" @click="toggleRule(r)">{{ t(r.enabled ? "dist.pause_action" : "dist.enable") }}</n-button>
            <n-button size="small" quaternary :disabled="busy" @click="open(r)">{{ t("dist.edit") }}</n-button>
            <n-button size="small" quaternary @click="history(r)">{{ t("dist.deliveries") }}</n-button>
            <n-button v-if="r.enabled && (r.reconciliation || r.target_reconciliation)" size="small" quaternary :disabled="busy" @click="scheduleReconciliation(r)">
              {{ t("dist.reconcile.schedule") }}
            </n-button>
            <n-popconfirm v-if="mayDelete" @positive-click="remove(r)"><template #trigger><n-button size="small" quaternary type="error" :disabled="busy">{{ t("dist.remove") }}</n-button></template>{{ t("dist.remove_hint") }}</n-popconfirm>
          </n-space>
        </n-list-item>
      </n-list>
    </n-card>
    <n-modal v-model:show="editing" preset="card" class="modal-responsive" :title="t(draft.id ? 'dist.edit_rule' : 'dist.new')"
      :content-style="{ maxHeight: '66dvh', overflowY: 'auto' }" :closable="!busy" :mask-closable="!busy" :close-on-esc="!busy">
      <n-form label-placement="top" :disabled="busy">
        <n-form-item :label="t('dist.source')">
          <n-select :value="sourceValue" :options="sourceOptions" :loading="loadingJoined" :placeholder="t('dist.select_source')" filterable :filter="filterSource" @update:value="selectSource" />
          <template v-if="joinedError" #feedback><n-button text @click="loadJoined()">{{ t("dist.source_retry") }}</n-button></template>
        </n-form-item>
        <template v-if="draft.external_source">
          <n-form-item v-if="manualExternal" :label="t('dist.external_channel')">
            <n-input :value="draft.external_source?.username" placeholder="https://t.me/channel" maxlength="75" @update:value="setExternalUsername" />
          </n-form-item>
          <n-form-item :label="t('dist.external_collector')">
            <n-select :value="collectorValue" :options="collectorOptions" :loading="loadingCollectors" :placeholder="t('dist.external_collector')" @update:value="selectCollector" />
          </n-form-item>
          <n-space v-if="!loadingCollectors && !collectorOptions.length" align="center" size="small">
            <n-text depth="2">{{ t(externalReady ? collectorHint : 'dist.external_disabled') }}</n-text>
            <router-link v-if="externalReady && mayManageAccounts" :to="{ name: 'UserBot' }">{{ t('platform.nav.telegram_accounts') }}</router-link>
          </n-space>
          <template v-if="draft.external_source?.edge_device_id">
            <n-form-item v-if="draft.external_source?.telegram_chat_id" :label="t('dist.external_edge_authorize')">
              <n-input :value="'sakura-worker edge allow --channel=' + draft.external_source?.telegram_chat_id" readonly />
            </n-form-item>
            <n-text v-else depth="2">{{ t('dist.external_edge_after_save') }}</n-text>
          </template>
          <n-text v-if="draft.mode === 'native'" depth="2">{{ t('dist.native_target_hint') }}</n-text>
          <n-text v-else-if="!externalMediaReady" depth="2">{{ t('dist.external_media_storage') }}</n-text>
        </template>
        <n-form-item :label="t('dist.target')"><n-select v-model:value="draft.target_asset" :options="channelOptions.filter(o=>o.value!==draft.source_asset)" filterable :placeholder="t('dist.select_target')"/></n-form-item>
        <n-form-item :label="t('dist.mode')"><n-select v-model:value="draft.mode" :options="modeOptions"/></n-form-item>
        <n-form-item><n-checkbox v-model:checked="draft.enabled">{{ t("dist.enable") }}</n-checkbox></n-form-item>
        <template v-if="draft.mode==='smart' && mayPay && draft.enabled">
          <n-form-item :label="t('dist.instruction')"><n-input v-model:value="smart.instruction" type="textarea" /></n-form-item>
          <n-form-item v-if="credentials.length" :label="t('dist.model_source')">
            <n-select :value="smart.credential_id" :options="credentialOptions" @update:value="selectCredential" />
          </n-form-item>
          <n-form-item :label="t('dist.rewrite_model')">
            <n-select :value="selectedModel ? modelKey(selectedModel) : null" :options="modelChoices" :loading="modelsLoading"
              :placeholder="t('dist.select_model')" filterable @update:value="selectModel" />
          </n-form-item>
          <n-alert v-if="modelsError" type="error" class="mb-md">
            {{ t('dist.models_failed') }}
            <n-button text @click="loadSmartModels">{{ t('mguard.reload') }}</n-button>
          </n-alert>
          <p v-else-if="!modelsLoading && !modelChoices.length">{{ t('dist.no_models') }}</p>
          <template v-if="price">
            <n-text depth="2">{{ quote }}</n-text>
            <n-form-item><n-checkbox v-model:checked="consent">{{ t('dist.consent') }}</n-checkbox></n-form-item>
          </template>
        </template>
        <ForwardingFiltersForm
          :key="editorRevision"
          v-model="filters"
          :community="community"
          :mode="draft.mode"
          :source-asset="draft.source_asset || undefined"
          :external-username="draft.external_source?.username || undefined"
          :target-asset="draft.target_asset || undefined"
        />
        <n-form-item>
          <n-space vertical size="small">
            <n-checkbox v-model:checked="filters.require_review">{{ t("dist.review.require") }}</n-checkbox>
            <n-text v-if="filters.require_review" depth="2">
              {{ t(draft.mode === "smart" ? "dist.review.smart_hint" : "dist.review.hint") }}
            </n-text>
          </n-space>
        </n-form-item>
        <n-form-item :label="t('dist.on_delete')"><n-select v-model:value="draft.delete_policy" :options="choices(['mark','delete','keep'])"/></n-form-item>
        <n-form-item><n-checkbox v-model:checked="draft.sync_edits">{{ t("dist.sync_edits") }}</n-checkbox></n-form-item>
      </n-form>
      <template #footer>
        <n-space vertical>
          <n-alert v-if="error" type="error">{{ t(error) }}</n-alert>
          <n-space justify="end">
            <n-button :disabled="busy" @click="editing=false">{{ t("onboarding.close") }}</n-button>
            <n-button type="primary" :loading="busy" :disabled="!valid" @click="save">{{ t("dist.save_rule") }}</n-button>
          </n-space>
        </n-space>
      </template>
    </n-modal>
    <ForwardingReviewQueue v-if="reviewing" :key="community" :community="community" :route-label="reviewRoute"
      @close="reviewing = false" />
    <n-modal v-model:show="viewing" preset="card" class="modal-responsive" :title="t('dist.deliveries')">
      <n-space justify="end"><n-button secondary size="small" :loading="loading" @click="selected && history(selected)">{{ t("mguard.reload") }}</n-button></n-space>
      <n-alert v-if="error" type="error">{{ t(error) }}</n-alert>
      <n-text v-if="usage" depth="2">{{ t('dist.total_usage',{calls:usage.calls,input:usage.input_tokens,output:usage.output_tokens,cost:formatMicrosUSD(usage.cost_micros)}) }}</n-text>
      <n-empty v-if="!items.length && !loading" :description="t('mguard.empty')" />
      <n-list v-else><n-list-item v-for="m in items" :key="m.id">
        <n-space align="center"><strong>#{{ m.source_message_id }} → {{ m.target_message_id ? '#'+m.target_message_id : '—' }}</strong><n-tag size="small">{{ t('dist.state.'+m.status) }}</n-tag></n-space>
        <n-text v-if="m.reason" depth="3">{{ t('dist.reason.'+m.reason) }}</n-text>
        <n-button v-if="m.rule_id === selected?.id && ['blocked','failed'].includes(m.status) && !['protected_content','external_media_unsupported','external_media_too_large','album_already_dispatched','smart_result_unconfirmed','smart_output_invalid','native_edit_unsupported'].includes(m.reason) && selected?.enabled" size="tiny" secondary :disabled="busy" @click="retry(m)">{{ t("webhook.retry") }}</n-button>
      </n-list-item></n-list>
    </n-modal>
  </div>
</template>
<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import { computed, onMounted, ref, watch } from "vue";
import { isAxiosError } from "axios";
import { useMessage } from "naive-ui";
import api from "@/api/client";
import { useAuthSession } from "@/api/auth";
import { listCommunities, listManagedChats, type Community, type ManagedChat } from "@/api/onboarding";
import { useI18n } from "@/i18n";
import { listBYOKCredentials, formatMicrosUSD, type PlatformModelPrice, type BYOKCredentialItem } from "@/api/billing";
import { hostedBots, type HostedBot } from "@/api/hosted-userbots";
import { edgeDevices, type EdgeDevice } from "@/api/edge-relay";
import { userBotListChannels, type UserBotChannel } from "@/api/modules";
import { filtersForMode, type DeliveryReview, type DistributionFilters } from "@/api/distribution";
import ForwardingFiltersForm from "./ForwardingFiltersForm.vue";
import ForwardingReviewQueue from "./ForwardingReviewQueue.vue";
interface SmartPolicy {
  model: string;
  provider_id?: string;
  price_version: string;
  credential_id: string;
  instruction: string;
}
interface ForwardingModel {
  model: string;
  provider_id: string;
  provider_name: string;
  name: string;
  price: PlatformModelPrice | null;
}
interface ExternalSource { username: string; title?: string; telegram_chat_id?: number; userbot_id?: string; edge_device_id?: string }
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
  filters?: DistributionFilters;
  reconciliation?: { state: string; checked_at: number };
  target_reconciliation?: { state: string; checked_at: number };
}

interface Mapping {
  id: string;
  rule_id: string;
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
const hostedReady = ref(false);
const edgeReady = ref(false);
const originalUserBot = ref("");
const externalReady = computed(() => hostedReady.value || edgeReady.value || !!originalUserBot.value);
const externalMediaReady = ref(false);
const externalNativeReady = ref(false);
const originalNativeReady = ref(false);
const hostedCollectors = ref<HostedBot[]>([]);
const edgeCollectors = ref<EdgeDevice[]>([]);
const loadingCollectors = ref(false);
const rules = ref<Rule[]>([]);
const editing = ref(false);
const joinedChannels = ref<UserBotChannel[]>([]);
const loadingJoined = ref(false);
const joinedError = ref(false);
const manualExternal = ref(false);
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
const filters = ref<DistributionFilters>({});
const editorRevision = ref(0);
const smartDefaults=():SmartPolicy=>({model:"",price_version:"",credential_id:"",instruction:""});
const smart=ref<SmartPolicy>(smartDefaults());
const consent=ref(false);
const mayPay=computed(()=>session.value?.roles?.includes("tenant_owner"));
const mayManageAccounts = computed(() => session.value?.roles?.some(role => role === "tenant_owner" || role === "tenant_admin"));
const credentials=ref<BYOKCredentialItem[]>([]);
const credentialOptions=computed(()=>[{label:t("dist.platform_model"),value:""},...credentials.value.map(c=>({label:c.name,value:c.id}))]);
const models = ref<ForwardingModel[]>([]);
const modelsLoading = ref(false);
const modelsError = ref(false);
let modelSequence = 0;
const modelKey = (model: ForwardingModel) => JSON.stringify([model.provider_id, model.model]);
const modelChoices = computed(() => models.value.map(model => ({
  value: modelKey(model),
  label: [model.name || model.model, model.name && model.name !== model.model ? model.model : "", model.provider_name].filter(Boolean).join(" · "),
})));
const selectedModel = computed(() => {
  const matches = models.value.filter(model => model.model === smart.value.model &&
    (!smart.value.provider_id || model.provider_id === smart.value.provider_id));
  return matches.length === 1 ? matches[0] : undefined;
});
const price = computed(() => selectedModel.value?.price ?? null);
function selectCredential(value: string) {
  smart.value.credential_id = value;
  smart.value.provider_id = undefined;
  smart.value.model = "";
}
function selectModel(value: string) {
  const model = models.value.find(item => modelKey(item) === value);
  smart.value.provider_id = model?.provider_id;
  smart.value.model = model?.model ?? "";
}
const quote=computed(()=>{
  const p=price.value;
  if(!p)return "";
  return [t("dist.input_price")+" "+formatMicrosUSD(p.input_micros_per_1m),
    t("dist.output_price")+" "+formatMicrosUSD(p.output_micros_per_1m),
    t("ai.pricing.cache_read")+" "+formatMicrosUSD(p.cache_read_micros_per_1m || Math.floor(p.input_micros_per_1m/4)),
    t("ai.pricing.cache_write")+" "+formatMicrosUSD(p.cache_write_micros_per_1m || p.input_micros_per_1m),
    t("ai.pricing.reasoning")+" "+formatMicrosUSD(p.reasoning_micros_per_1m || p.output_micros_per_1m)].join(" · ");
});
watch([smart,draft,price,filters],()=>{consent.value=false},{deep:true,flush:"sync"});
const base = computed(() => "/v1/communities/" + encodeURIComponent(community.value) + "/forwarding/rules");
async function loadSmartModels() {
  const key = ++modelSequence;
  models.value = [];
  modelsError.value = false;
  const active = editing.value && mayPay.value && draft.value.mode === "smart" && draft.value.enabled && community.value;
  modelsLoading.value = Boolean(active);
  if (!active) return;
  const credential = smart.value.credential_id;
  const result = await Promise.allSettled([
    api.get<{ data: { items: ForwardingModel[] } }>(base.value.replace(/\/rules$/, "/models"), {
      params: credential ? { credential_id: credential } : undefined,
    }),
    listBYOKCredentials(),
  ]);
  if (key !== modelSequence) return;
  const [catalog, byok] = result;
  if (byok.status === "fulfilled") credentials.value = byok.value.items.filter(c => c.enabled);
  if (catalog.status === "fulfilled") models.value = catalog.value.data.data.items;
  else modelsError.value = true;
  const saved = draft.value.smart;
  if (credential && saved?.credential_id === credential && saved.model &&
    credentials.value.some(c => c.id === credential) && !models.value.some(model => model.model === saved.model)) {
    models.value.push({ provider_id: "", provider_name: "", model: saved.model, name: saved.model, price: null });
  }
  modelsLoading.value = false;
}
watch([editing, editorRevision, community, () => draft.value.mode, () => draft.value.enabled, () => smart.value.credential_id],
  () => { void loadSmartModels(); });
const mayDelete = computed(() =>
  session.value?.roles?.some(role => role === "tenant_owner" || role === "tenant_admin")
  || roles.value[community.value] === "community_admin");
const channelOptions = computed(() => channels.value.map(c => ({
  label: getChannelName(c.telegram_chat_id, c.username, c.title), value: c.id,
})));
const channelName = (id: string) => channelOptions.value.find(c => c.value === id)?.label ?? id;
const reviewing = ref(false);
function ruleRoute(rule: Rule) {
  const source = rule.external_source;
  const sourceName = source ? getChannelName(source.telegram_chat_id, source.username, source.title) : channelName(rule.source_asset);
  return `${sourceName} → ${channelName(rule.target_asset)}`;
}
function reviewRoute(review: DeliveryReview) {
  const rule = rules.value.find((item) => item.id === review.rule_id);
  return rule ? ruleRoute(rule) : channelName(review.target_asset);
}
const externalValue = "external-public-channel";
const joinedPrefix = "userbot-channel:";
const usernameKey = (value: string) => value.trim().replace(/^(?:https?:\/\/t\.me\/|@)/i, "").replace(/\/$/, "").toLowerCase();
const sourceValue = computed(() => {
  const source = draft.value.external_source;
  return source ? (manualExternal.value ? externalValue : joinedPrefix + usernameKey(source.username)) : draft.value.source_asset || null;
});
const canCreate = computed(() => channels.value.length > 0);
const sourceOptions = computed(() => {
  const options = new Map<string, { label: string; value: string }>();
  for (const channel of joinedChannels.value) {
    if (!channel.username) continue;
    const value = joinedPrefix + usernameKey(channel.username);
    options.set(value, { value, label: getChannelName(channel.id, channel.username, channel.title) });
  }
  const source = draft.value.external_source;
  if (source?.username && !manualExternal.value) {
    const value = joinedPrefix + usernameKey(source.username);
    if (!options.has(value)) options.set(value, { value, label: getChannelName(source.telegram_chat_id, source.username, source.title) });
  }
  return [
    ...options.values(), ...channelOptions.value,
    ...(externalReady.value ? [{ label: t("dist.enter_link"), value: externalValue }] : []),
  ];
});
function filterSource(pattern: string, option: { label?: string | number }) {
  const name = usernameKey(pattern);
  return String(option.label ?? "").toLowerCase().includes(name);
}
const collectorValue = computed(() => {
  const source = draft.value.external_source;
  if (source?.edge_device_id) return "edge:" + source.edge_device_id;
  if (source?.userbot_id) return "userbot:" + source.userbot_id;
  return null;
});
const collectorOptions = computed(() => {
  const options = [
    ...(originalUserBot.value ? [{ label: t("dist.original_userbot"), value: "userbot:" + originalUserBot.value }] : []),
    ...hostedCollectors.value.map(c => ({ label: c.telegram_id ? "UserBot · " + c.telegram_id : "UserBot", value: "userbot:" + c.id })),
    ...edgeCollectors.value.map(c => ({ label: c.name ? "Edge Relay · " + c.name : "Edge Relay", value: "edge:" + c.id })),
  ];
  const current = collectorValue.value;
  if (draft.value.id && current && !options.some(c => c.value === current)) {
    options.push({ label: draft.value.external_source?.edge_device_id ? "Edge Relay" : "UserBot", value: current });
  }
  return options;
});
const collectorHint = computed(() => hostedReady.value && edgeReady.value
  ? "dist.external_collector_bind" : edgeReady.value ? "dist.external_edge_bind" : "dist.external_bind");
const nativeAvailable = computed(() => {
  const source = draft.value.external_source;
  if (!source) return true;
  if (!source.userbot_id) return false;
  return source.userbot_id === originalUserBot.value ? originalNativeReady.value : externalNativeReady.value;
});
const modeOptions = computed(() => {
  const modes = ["copy", "native"];
  if (mayPay.value || draft.value.mode === "smart") modes.push("smart");
  return choices(modes).map(option => ({
    ...option, disabled: option.value === "native" && !nativeAvailable.value,
  }));
});
const valid = computed(() => !!draft.value.target_asset
  && (draft.value.external_source
    ? !!draft.value.external_source.username.trim() && !!collectorValue.value
    : !!draft.value.source_asset && draft.value.source_asset !== draft.value.target_asset)
  && (draft.value.mode !== "native" || !draft.value.enabled || nativeAvailable.value)
  && (draft.value.mode!=="smart" || !draft.value.enabled ||
    (mayPay.value && !!selectedModel.value && (!price.value || consent.value) && smart.value.instruction.trim())));
const choices = (keys: string[]) => keys.map(value => ({ label: t("dist." + value), value }));

function selectSource(value: string) {
  manualExternal.value = value === externalValue;
  if (value === externalValue) {
    draft.value.source_asset = "";
    draft.value.external_source ??= { username: "" };
    selectDefaultCollector();
    if (draft.value.mode === "native" && !nativeAvailable.value) draft.value.mode = "copy";
  } else if (value.startsWith(joinedPrefix)) {
    const channel = joinedChannels.value.find(item => item.username && joinedPrefix + usernameKey(item.username) === value);
    if (!channel?.username) return;
    draft.value.source_asset = "";
    draft.value.external_source = { username: channel.username, title: channel.title, userbot_id: originalUserBot.value };
    if (draft.value.mode === "native" && !nativeAvailable.value) draft.value.mode = "copy";
  } else {
    draft.value.source_asset = value;
    draft.value.external_source = undefined;
    if (value === draft.value.target_asset) draft.value.target_asset = "";
  }
}

function setExternalUsername(value: string) {
  if (draft.value.external_source) draft.value.external_source.username = value;
}

function selectCollector(value: string) {
  const source = draft.value.external_source;
  if (!source || !collectorOptions.value.some(c => c.value === value)) return;
  const edge = value.startsWith("edge:");
  source.edge_device_id = edge ? value.slice("edge:".length) : undefined;
  source.userbot_id = edge ? undefined : value.slice("userbot:".length);
  if (draft.value.mode === "native" && !nativeAvailable.value) draft.value.mode = "copy";
}

function selectDefaultCollector() {
  if (collectorValue.value) return;
  if (originalUserBot.value) selectCollector("userbot:" + originalUserBot.value);
  else if (collectorOptions.value.length === 1) selectCollector(collectorOptions.value[0].value);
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
    DISTRIBUTION_ORIGINAL_USERBOT_OFFLINE: "dist.original_offline",
    DISTRIBUTION_EDGE_REQUIRED: "dist.external_edge_bind",
    INVALID_DISTRIBUTION_FILTERS: "dist.filter.invalid",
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
    channels.value = assets.filter(c => c.chat_type === "channel" && c.enabled !== false);
    rules.value = res.data.data.items;
    const manageCollectors = !!session.value?.csrf_token && mayManageAccounts.value === true;
    hostedReady.value = manageCollectors && res.data.data.external_source_ready === true;
    edgeReady.value = manageCollectors && res.data.data.external_edge_ready === true;
    originalUserBot.value = res.data.data.original_userbot_id ?? "";
    externalMediaReady.value = res.data.data.external_media_ready === true;
    externalNativeReady.value = res.data.data.external_native_ready === true;
    originalNativeReady.value = res.data.data.original_native_ready === true;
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
  reviewing.value = false;
  channels.value = [];
  hostedReady.value = false;
  edgeReady.value = false;
  joinedChannels.value = [];
  joinedError.value = false;
  originalUserBot.value = "";
  credentials.value = [];
  externalMediaReady.value = false;
  externalNativeReady.value = false;
  originalNativeReady.value = false;
  rules.value = [];
  void reload();
});

async function open(rule?: Rule) {
  draft.value = rule ? { ...rule, external_source: rule.external_source && { ...rule.external_source } } : defaults();
  const opened = draft.value;
  filters.value = { ...rule?.filters };
  credentials.value = [];
  editorRevision.value++;
  manualExternal.value = false;
  hostedCollectors.value = [];
  edgeCollectors.value = [];
  loadingCollectors.value = externalReady.value;
  if (!rule && channels.value.length === 1) draft.value.target_asset = channels.value[0].id;
  smart.value={...smartDefaults(),...rule?.smart};
  consent.value=false;
  error.value = "";
  editing.value = true;
  if (originalUserBot.value) void loadJoined();
  const key=sequence;
  const isOpen = () => key === sequence && editing.value && draft.value === opened;
  const loadCollectors = Promise.allSettled([
    hostedReady.value ? hostedBots() : null,
    edgeReady.value ? edgeDevices() : null,
  ]).then(([hosted, edge]) => {
    if (!isOpen()) return;
    if (hosted.status === "fulfilled" && hosted.value) {
      hostedCollectors.value = (hosted.value.items ?? []).filter(c => c.owned && c.state === "ready");
    }
    if (edge.status === "fulfilled" && edge.value) {
      edgeCollectors.value = (edge.value.items ?? []).filter(c => c.owned && c.state === "active" && c.expires_ms > Date.now());
    }
    selectDefaultCollector();
    loadingCollectors.value = false;
  });
  await loadCollectors;
}

async function loadJoined() {
  if (!originalUserBot.value || loadingJoined.value) return;
  const key = community.value;
  loadingJoined.value = true;
  joinedError.value = false;
  try {
    const result = await userBotListChannels();
    if (community.value !== key) return;
    if (!result.success) throw new Error();
    joinedChannels.value = result.channels ?? [];
  } catch {
    if (community.value === key) joinedError.value = true;
  } finally {
    loadingJoined.value = false;
  }
}

function saveInput(rule: Rule, draftFilters?: DistributionFilters, policy?: SmartPolicy, permit = false) {
  const { revision, source_asset, external_source, target_asset, mode, delete_policy, sync_edits, enabled } = rule;
  const source = external_source && {
    username: external_source.username, userbot_id: external_source.userbot_id, edge_device_id: external_source.edge_device_id,
  };
  return { revision, source_asset, external_source: source, target_asset, mode, delete_policy, sync_edits, enabled,
    filters: draftFilters && filtersForMode(draftFilters, mode), smart: policy, consent: !!policy && permit };
}

async function toggleRule(rule: Rule) {
  if (busy.value) return;
  if (!rule.enabled && rule.mode === "smart") {
    void open({ ...rule, enabled: true });
    return;
  }
  busy.value = true;
  error.value = "";
  try {
    await api.put(base.value + "/" + rule.id, saveInput({ ...rule, enabled: !rule.enabled }));
    await reload();
  } catch (e) {
    problem(e);
  } finally {
    busy.value = false;
  }
}

async function save() {
  if (!valid.value || busy.value) return;
  busy.value = true;
  error.value = "";
  const { id, mode, enabled } = draft.value;
  const selected = selectedModel.value;
  const policy = mode === "smart" && enabled && selected ? {
    instruction: smart.value.instruction,
    credential_id: smart.value.credential_id,
    provider_id: selected.provider_id,
    model: selected.model,
    price_version: price.value?.price_version ?? "",
  } : undefined;
  const body = saveInput(draft.value, filters.value, policy, !price.value || consent.value);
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
