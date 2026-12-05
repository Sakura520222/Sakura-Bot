<template>
  <section>
    <h2 class="page-title">{{ t("flows.title") }}</h2>
    <n-form-item :label="t('flows.community')">
      <n-select
        v-model:value="community"
        :disabled="busy"
        :options="communities.map((c) => ({ label: c.name, value: c.id }))"
        @update:value="chooseCommunity"
      />
    </n-form-item>
    <n-alert v-if="error" type="error" class="mb-md">{{ error }}</n-alert>
    <template v-if="community">
      <n-card size="small" :title="t('flows.rules')">
        <template #header-extra
          ><n-button size="small" :disabled="busy" @click="edit()">{{
            t("flows.new")
          }}</n-button></template
        >
        <n-empty
          v-if="!rules.length && !loading"
          :description="t('flows.empty')"
        />
        <n-list v-else>
          <n-list-item v-for="rule in rules" :key="rule.id">
            <n-space justify="space-between" align="center" wrap>
              <div>
                <n-text strong>{{ rule.definition.name }}</n-text> ·
                {{ triggerLabel(rule.definition.trigger) }} · v{{
                  rule.version
                }}
              </div>
              <n-space align="center">
                <n-tag
                  size="small"
                  :type="rule.enabled ? 'success' : 'default'"
                  >{{
                    t(rule.enabled ? "flows.enabled" : "flows.paused")
                  }}</n-tag
                >
                <n-button size="small" :disabled="busy" @click="edit(rule)">{{
                  t("flows.edit")
                }}</n-button>
                <n-popconfirm @positive-click="remove(rule)">
                  <template #trigger
                    ><n-button size="small" :disabled="busy">{{
                      t("flows.remove")
                    }}</n-button></template
                  >
                  {{ t("flows.remove_rule") }}
                </n-popconfirm>
                <n-button
                  v-if="rule.enabled && rule.definition.trigger === 'manual'"
                  size="small"
                  :disabled="!asset || busy"
                  @click="start(rule)"
                  >{{ t("flows.run") }}</n-button
                >
              </n-space>
            </n-space>
          </n-list-item>
        </n-list>
        <n-form-item
          v-if="
            rules.some((r) => r.enabled && r.definition.trigger === 'manual')
          "
          :label="t('flows.target')"
          class="mt-md"
        >
          <n-select
            v-model:value="asset"
            :options="
              assets.map((a) => ({
                label: getChannelName(a.telegram_chat_id, a.username, a.title),
                value: a.id,
              }))
            "
          />
        </n-form-item>
      </n-card>
      <n-card
        v-if="tags.length"
        class="mt-md"
        size="small"
        :title="t('flows.tags')"
      >
        <n-space
          ><n-tag v-for="tag in tags" :key="tag.asset_id + tag.label">
            {{
              assets.find((a) => a.id === tag.asset_id)?.title || tag.asset_id
            }}
            · {{ tag.label }}
          </n-tag></n-space
        >
      </n-card>
      <n-card
        v-if="draft"
        class="mt-md"
        size="small"
        :title="draft.id ? t('flows.edit') : t('flows.new')"
      >
        <n-form label-placement="top">
          <n-form-item :label="t('flows.name')"
            ><n-input v-model:value="draft.definition.name" :maxlength="120"
          /></n-form-item>
          <n-form-item :label="t('flows.trigger')"
            ><n-select
              v-model:value="draft.definition.trigger"
              :options="triggers"
          /></n-form-item>
          <template v-if="['schedule','member.joined','guard.report','ai.classified'].includes(draft.definition.trigger)">
            <n-form-item v-if="draft.definition.trigger==='schedule'" :label="t('flows.cron')">
              <n-input
                v-model:value="draft.definition.cron"
                placeholder="0 9 * * *"
              />
            </n-form-item>
            <n-form-item :label="t('flows.target')">
              <n-select
                v-model:value="draft.definition.managed_chat_id"
                :options="
                  assets.filter(a=>!['member.joined','guard.report'].includes(draft?.definition.trigger || '') || a.chat_type==='group' || a.chat_type==='supergroup').map((a) => ({
                    label: getChannelName(a.telegram_chat_id, a.username, a.title),
                    value: a.id,
                  }))
                "
              />
            </n-form-item>
          </template>
          <n-text v-if="['member.joined','guard.report','ai.classified'].includes(draft.definition.trigger)" depth="3">{{t('flows.signal_help')}}</n-text>
          <n-form-item :label="t('flows.contains')"
            ><n-input
              v-model:value="draft.definition.contains"
              :maxlength="128"
              clearable
          /></n-form-item>
          <n-form-item :label="t('flows.then')"
            ><WorkflowSteps v-model:steps="draft.definition.then"
          /></n-form-item>
          <n-form-item
            v-if="
              draft.definition.contains || draft.definition.otherwise.length
            "
            :label="t('flows.otherwise')"
          >
            <WorkflowSteps v-model:steps="draft.definition.otherwise" />
          </n-form-item>
          <n-form-item
            v-if="
              [...draft.definition.then, ...draft.definition.otherwise].some(
                (s) => s.kind === 'tag',
              )
            "
            :label="t('flows.allow_tags')"
          >
            <n-switch v-model:value="draft.definition.allow_tags" />
          </n-form-item>
          <n-form-item :label="t('flows.enabled')"
            ><n-switch v-model:value="draft.enabled"
          /></n-form-item>
          <n-form-item :label="t('flows.sample')"
            ><n-input v-model:value="sample" :maxlength="2000"
          /></n-form-item>
          <n-space align="center">
            <n-button :disabled="busy" @click="preview">{{
              t("flows.preview")
            }}</n-button>
            <n-button type="primary" :disabled="busy" @click="save">{{
              t("flows.save")
            }}</n-button>
            <n-button :disabled="busy" @click="draft = null">{{
              t("flows.close")
            }}</n-button>
          </n-space>
          <n-text v-if="simulation" depth="3">{{ simulation }}</n-text>
        </n-form>
      </n-card>
      <n-card class="mt-md" size="small" :title="t('flows.blocking')">
        <template #header-extra>
          <n-button size="small" :loading="blockingLoading" :disabled="busy" @click="loadBlocking()">
            {{ t("flows.refresh") }}
          </n-button>
        </template>
        <n-alert v-if="blockingError" type="error" class="mb-md">
          {{ t("flows.blocking_error") }}
        </n-alert>
        <n-list v-if="blocking?.items.length">
          <n-list-item v-for="run in blocking.items" :key="run.id">
            <n-space align="center" justify="space-between" wrap>
              <n-space vertical size="small">
                <n-space align="center" size="small">
                  <n-text strong>{{ run.name || run.workflow_id }} · v{{ run.version }}</n-text>
                  <n-tag size="small" :type="run.state === 'failed' ? 'error' : 'warning'">
                    {{ t("flows." + run.state) }}
                  </n-tag>
                </n-space>
                <n-space align="center" size="small">
                  <n-text depth="3">{{ run.asset_name || run.asset_id }}</n-text>
                  <n-text depth="3">{{ t("flows.blocking_step", { step: run.step + 1 }) }}</n-text>
                  <n-text depth="3">{{ t("flows.blocking_attempts", { count: run.attempts }) }}</n-text>
                  <n-text depth="3">{{ t("flows.blocking_queued", { count: run.queued_after }) }}</n-text>
                  <n-text depth="3"><n-time :time="run.updated_at" /></n-text>
                </n-space>
                <n-text v-if="run.reason === 'definition_unavailable'" depth="3">
                  {{ t("flows.blocking_definition_unavailable") }}
                </n-text>
              </n-space>
              <n-space v-if="canDecide" size="small">
                <n-button
                  v-for="decision in runDecisions(run.state)"
                  :key="decision"
                  size="small"
                  :disabled="busy || blockingLoading"
                  @click="decide(run, decision)"
                >
                  {{ t("flows." + decision) }}
                </n-button>
              </n-space>
            </n-space>
          </n-list-item>
        </n-list>
        <n-empty
          v-else-if="!blockingLoading && !blockingError"
          :description="t('flows.blocking_empty')"
        />
        <n-space v-if="blocking?.next" justify="end" class="mt-md">
          <n-button
            size="small"
            :loading="blockingLoading"
            :disabled="busy"
            @click="loadBlocking(blocking?.next)"
          >
            {{ t("flows.blocking_more") }}
          </n-button>
        </n-space>
      </n-card>
      <n-card class="mt-md" size="small" :title="t('flows.runs')">
        <template #header-extra
          ><n-button size="small" :loading="loading" @click="refresh">{{
            t("flows.refresh")
          }}</n-button></template
        >
        <n-empty v-if="!runs.length" :description="t('flows.no_runs')" />
        <n-list v-else
          ><n-list-item v-for="run in runs" :key="run.id">
            <n-space align="center" justify="space-between" wrap>
              <n-text
                >{{ run.name }} · v{{ run.version }} ·
                {{ t("flows." + run.state) }}</n-text
              >
              <n-space v-if="canDecide" size="small">
                <n-button
                  v-for="decision in runDecisions(run.state)"
                  :key="decision"
                  size="small"
                  :disabled="busy || blockingLoading"
                  @click="decide(run, decision)"
                >
                  {{ t("flows." + decision) }}
                </n-button>
              </n-space>
            </n-space>
          </n-list-item></n-list
        >
      </n-card>
      <n-card
        v-if="activity.length"
        class="mt-md"
        size="small"
        :title="t('flows.activity')"
      >
        <n-list
          ><n-list-item v-for="(entry, i) in activity" :key="entry.run_id + i">
            {{ new Date(entry.created_at).toLocaleString() }} ·
            {{ t("flows." + entry.kind) }} {{ entry.detail }}
          </n-list-item></n-list
        >
      </n-card>
    </template>
  </section>
</template>

<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import { computed, onMounted, onUnmounted, ref, toRaw } from "vue";
import { isAxiosError } from "axios";
import { useMessage } from "naive-ui";
import { useI18n } from "@/i18n";
import {
  listCommunities,
  listManagedChats,
  type Community,
  type ManagedChat,
} from "@/api/onboarding";
import {
  decideFlow,
  listBlockingFlows,
  listFlows,
  removeFlow,
  previewFlow,
  saveFlow,
  startFlow,
  type BlockingFlowsPage,
  type FlowActivity,
  type FlowRule,
  type FlowRun,
} from "@/api/workflows";
import { saveError } from "@/composables/autosave";
import WorkflowSteps from "./WorkflowSteps.vue";

const { t } = useI18n();
const message = useMessage();
const communities = ref<Community[]>([]),
  community = ref(""),
  assets = ref<ManagedChat[]>([]),
  asset = ref("");
const rules = ref<FlowRule[]>([]),
  runs = ref<FlowRun[]>([]),
  activity = ref<FlowActivity[]>([]);
const draft = ref<FlowRule | null>(null),
  sample = ref(""),
  simulation = ref("");
const busy = ref(false),
  loading = ref(false),
  error = ref("");
const blocking = ref<BlockingFlowsPage>();
const blockingLoading = ref(false);
const blockingError = ref(false);
const canDecide = computed(() => blocking.value?.can_decide === true);
let blockingRequest: AbortController | undefined;
const tags = ref<{ asset_id: string; label: string }[]>([]);
const keys = new Map<string, string>();
let generation = 0;
let disposed = false;
const triggerLabel = (v: string) => t("flows.trigger_" + v.replace(".", "_"));
const triggers = computed(() =>
  [
    "manual",
    "external",
    "chat.bound",
    "archive.message",
    "archive.removed",
    "member.joined",
    "guard.report",
    "ai.classified",
    "schedule",
  ].map((value) => ({ label: triggerLabel(value), value })),
);
async function refresh() {
  const cid = community.value,
    seq = ++generation;
  if (!cid || disposed) return;
  loading.value = true;
  const blockingRefresh = loadBlocking();
  try {
    const [data, chats] = await Promise.all([
      listFlows(cid),
      listManagedChats(cid, new AbortController().signal),
    ]);
    if (seq !== generation) return;
    tags.value = data.tags ?? [];
    rules.value = data.items ?? [];
    runs.value = data.runs ?? [];
    activity.value = data.activity ?? [];
    assets.value = chats;
    if (!chats.some((c) => c.id === asset.value))
      asset.value = chats[0]?.id ?? "";
    error.value = "";
  } catch (e) {
    if (seq === generation) error.value = saveError(e) || t("flows.error");
  } finally {
    if (seq === generation) loading.value = false;
  }
  await blockingRefresh;
}
async function loadBlocking(after = "") {
  const cid = community.value;
  blockingRequest?.abort();
  if (!cid || disposed) {
    blockingLoading.value = false;
    return;
  }
  const controller = new AbortController();
  blockingRequest = controller;
  blockingLoading.value = true;
  blockingError.value = false;
  try {
    const data = await listBlockingFlows(cid, after, controller.signal);
    if (controller.signal.aborted) return;
    const previous = after ? blocking.value?.items ?? [] : [];
    const items = new Map(previous.map((item) => [item.id, item] as const));
    for (const item of data.items ?? []) items.set(item.id, item);
    blocking.value = { ...data, items: [...items.values()] };
  } catch (e) {
    if (!controller.signal.aborted) {
      if (isAxiosError(e) && e.response?.status === 403) blocking.value = undefined;
      blockingError.value = true;
    }
  } finally {
    if (!controller.signal.aborted) blockingLoading.value = false;
  }
}
function chooseCommunity() {
  tags.value = [];
  draft.value = null;
  asset.value = "";
  assets.value = [];
  rules.value = [];
  runs.value = [];
  activity.value = [];
  blocking.value = undefined;
  blockingError.value = false;
  blockingRequest?.abort();
  blockingLoading.value = false;
  void refresh();
}
function edit(rule?: FlowRule) {
  draft.value = rule
    ? structuredClone(toRaw(rule))
    : {
        id: "",
        version: 0,
        enabled: false,
        definition: {
          name: "",
          trigger: "manual",
          contains: "",
          then: [{ kind: "notice", text: "" }],
          otherwise: [],
          allow_tags: false,
        },
      };
  draft.value.definition.otherwise ??= [];
  draft.value.definition.cron ??= "0 9 * * *";
  draft.value.definition.managed_chat_id ??= assets.value[0]?.id;
  sample.value = "";
  simulation.value = "";
  error.value = "";
}
async function action(fn: () => Promise<void>) {
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await fn();
  } catch (e) {
    error.value = saveError(e) || t("flows.error");
  } finally {
    busy.value = false;
  }
}
function save() {
  void action(async () => {
    if (!draft.value) return;
    const { id, version, enabled, definition } = draft.value;
    await saveFlow(community.value, id, { version, enabled, definition });
    draft.value = null;
    await refresh();
  });
}
function preview() {
  void action(async () => {
    if (!draft.value) return;
    const v = await previewFlow(
      community.value,
      draft.value.definition,
      sample.value,
    );
    simulation.value = [
      t("flows." + v.branch),
      ...(v.steps ?? []).map((s) => t("flows." + s.kind)),
    ].join(" → ");
  });
}
function start(rule: FlowRule) {
  void action(async () => {
    const scope = community.value + "/" + rule.id + "/" + asset.value;
    if (!keys.has(scope))
      keys.set(
        scope,
        Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) =>
          b.toString(16).padStart(2, "0"),
        ).join(""),
      );
    await startFlow(community.value, rule.id, asset.value, keys.get(scope)!);
    keys.delete(scope);
    await refresh();
  });
}
function remove(rule: FlowRule) {
  void action(async () => {
    await removeFlow(community.value, rule);
    if (draft.value?.id === rule.id) draft.value = null;
    await refresh();
  });
}
type FlowDecision = Parameters<typeof decideFlow>[2];
function runDecisions(state: string): FlowDecision[] {
  if (state === "approval") return ["approve", "cancel"];
  if (state === "failed") return ["retry", "cancel"];
  if (state === "running" || state === "queued") return ["cancel"];
  return [];
}
function decide(run: FlowRun, decision: FlowDecision) {
  if (!canDecide.value || blockingLoading.value) return;
  const cid = community.value;
  void action(async () => {
    try {
      await decideFlow(cid, run, decision);
    } catch (e) {
      if (!isAxiosError(e) || e.response?.status !== 409 || e.response.data?.code !== "WORKFLOW_CHANGED") throw e;
      if (!disposed && cid === community.value) {
        await refresh();
        if (!disposed && cid === community.value) message.warning(t("flows.blocking_changed"));
      }
      return;
    }
    if (cid === community.value) await refresh();
  });
}
onMounted(async () => {
  try {
    const directory = await listCommunities();
    if (disposed) return;
    communities.value = directory.items;
    community.value = communities.value[0]?.id ?? "";
    await refresh();
  } catch (e) {
    if (!disposed) error.value = saveError(e) || t("flows.error");
  }
});
onUnmounted(() => {
  disposed = true;
  generation++;
  blockingRequest?.abort();
});
</script>
