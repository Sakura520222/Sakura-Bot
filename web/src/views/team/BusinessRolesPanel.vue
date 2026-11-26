<template>
  <n-card size="small" :title="t('roles.title')">
    <template #header-extra
      ><n-button size="small" :loading="loading" @click="load">{{
        t("flows.refresh")
      }}</n-button></template
    >
    <n-alert v-if="error" type="error" closable @close="error = ''">{{
      error
    }}</n-alert>
    <n-tabs type="line">
      <n-tab-pane name="roles" :tab="t('roles.definitions')">
        <n-button @click="edit()">{{ t("roles.new") }}</n-button>
        <n-list
          ><n-list-item v-for="r in model.roles" :key="r.id"
            ><n-space justify="space-between" align="center">
              <div>
                <strong>{{ r.name }}</strong>
                <div>{{ r.permissions.map(label).join(" · ") }}</div>
              </div>
              <n-space v-if="r.enabled"
                ><n-button size="small" @click="edit(r)">{{
                  t("team.edit")
                }}</n-button>
                <n-popconfirm
                  @positive-click="
                    run(() =>
                      updateBusiness('delete', 'business-roles/' + r.id, {
                        version: r.version,
                      }),
                    )
                  "
                  ><template #trigger
                    ><n-button size="small">{{
                      t("roles.disable")
                    }}</n-button></template
                  >{{ t("roles.disable_confirm") }}</n-popconfirm
                ></n-space
              >
              <n-text v-else depth="3">{{ t("roles.revoked") }}</n-text>
            </n-space></n-list-item
          ></n-list
        >
      </n-tab-pane>
      <n-tab-pane name="assignments" :tab="t('roles.assignments')">
        <n-button
          :disabled="!roleOptions.length || !members.length"
          @click="assign()"
          >{{ t("roles.grant") }}</n-button
        >
        <n-list
          ><n-list-item v-for="g in model.grants" :key="g.id"
            ><n-space justify="space-between" align="center">
              <div>
                <strong
                  >{{ memberName(g.user_id) }} ·
                  {{ roleName(g.role_id) }}</strong
                >
                <div>
                  {{ scopeName(g.community_id) }} ·
                  {{ t("roles." + state(g)) }} · {{ deadline(g.expires_at_ms) }}
                </div>
              </div>
              <n-space v-if="roleOptions.some((r) => r.value === g.role_id)"
                ><n-button size="small" @click="assign(g)">{{
                  t("team.edit")
                }}</n-button>
                <n-popconfirm
                  v-if="state(g) === 'active'"
                  @positive-click="
                    run(() =>
                      updateBusiness('delete', 'business-grants/' + g.id, {
                        version: g.version,
                      }),
                    )
                  "
                  ><template #trigger
                    ><n-button size="small">{{
                      t("roles.revoke")
                    }}</n-button></template
                  >{{ t("roles.revoke_confirm") }}</n-popconfirm
                ></n-space
              >
            </n-space></n-list-item
          ></n-list
        >
      </n-tab-pane>
      <n-tab-pane name="audit" :tab="t('roles.history')">
        <n-empty v-if="!model.events.length" :description="t('spaces.empty')" />
        <n-list
          ><n-list-item v-for="e in model.events" :key="e.id"
            ><strong
              >{{ t("roles.event_" + e.action.replace(".", "_")) }} ·
              {{ e.details.name || roleName(e.role_id) }}</strong
            >
            <div>
              {{ memberName(e.actor_id) }} ·
              {{ new Date(e.at_ms).toLocaleString()
              }}<template v-if="e.user_id">
                · {{ memberName(e.user_id) }} ·
                {{ scopeName(e.community_id) }}</template
              >
            </div>
            <div v-if="e.details.permissions">
              {{ e.details.permissions.map(label).join(" · ") }}
            </div>
            <div v-if="e.details.expires_at_ms !== undefined">
              {{ deadline(e.details.expires_at_ms) }}
            </div>
          </n-list-item></n-list
        >
      </n-tab-pane>
    </n-tabs>
    <n-modal
      v-model:show="definition"
      preset="card"
      class="modal-responsive"
      :title="t(editing ? 'roles.edit' : 'roles.new')"
    >
      <n-form @submit.prevent="saveRole">
        <n-form-item :label="t('roles.name')"
          ><n-input v-model:value="name" :maxlength="80"
        /></n-form-item>
        <n-form-item :label="t('roles.permissions')"
          ><n-checkbox-group v-model:value="perms"
            ><n-space vertical
              ><n-checkbox v-for="p in model.catalog" :key="p" :value="p">{{
                label(p)
              }}</n-checkbox></n-space
            ></n-checkbox-group
          ></n-form-item
        >
        <n-button
          type="primary"
          attr-type="submit"
          :disabled="!perms.length || !name.trim()"
          :loading="busy"
          >{{ t("spaces.save") }}</n-button
        >
      </n-form>
    </n-modal>
    <n-modal
      v-model:show="granting"
      preset="card"
      class="modal-responsive"
      :title="t('roles.grant')"
    >
      <n-form @submit.prevent="saveGrant">
        <n-form-item :label="t('roles.role')"
          ><n-select
            v-model:value="rid"
            :disabled="!!target"
            :options="roleOptions"
        /></n-form-item>
        <n-form-item :label="t('roles.member')"
          ><n-select
            v-model:value="uid"
            :disabled="!!target"
            filterable
            :options="
              members.map((m) => ({
                value: m.user_id,
                label: m.display_name || m.username,
              }))
            "
        /></n-form-item>
        <n-form-item :label="t('roles.scope')"
          ><n-select
            v-model:value="cid"
            :disabled="!!target"
            :options="scopeOptions"
        /></n-form-item>
        <p>{{ t("roles.scope_hint") }}</p>
        <n-form-item :label="t('roles.expiry')"
          ><n-radio-group v-model:value="duration"
            ><n-space
              ><n-radio value="timed">{{ t("roles.timed") }}</n-radio
              ><n-radio value="permanent">{{
                t("roles.permanent")
              }}</n-radio></n-space
            ></n-radio-group
          ></n-form-item
        >
        <n-form-item v-if="duration === 'timed'" :label="t('roles.until')"
          ><n-date-picker v-model:value="until" type="datetime" clearable
        /></n-form-item>
        <n-button
          type="primary"
          attr-type="submit"
          :disabled="
            !rid || !uid || (duration === 'timed' && (!until || until <= clock))
          "
          :loading="busy"
          >{{ t("roles.grant") }}</n-button
        >
      </n-form>
    </n-modal>
  </n-card>
</template>
<script setup lang="ts">
import { computed, onMounted, onBeforeUnmount, ref } from "vue";
import {
  businessOverview,
  businessError,
  updateBusiness,
  type BusinessRoles,
  type BusinessRole,
  type BusinessGrant,
} from "@/api/business-roles";
import { useI18n } from "@/i18n";
import type { Community } from "@/api/onboarding";
import type { Member } from "@/api/team";
const props = defineProps<{ members: Member[]; communities: Community[] }>(),
  { t } = useI18n();
const model = ref<BusinessRoles>({
    catalog: [],
    roles: [],
    grants: [],
    events: [],
  }),
  busy = ref(false),
  loading = ref(false),
  error = ref("");
const definition = ref(false),
  editing = ref<BusinessRole | null>(null),
  name = ref(""),
  perms = ref<string[]>([]);
const granting = ref(false),
  target = ref<BusinessGrant | null>(null),
  rid = ref(""),
  uid = ref(""),
  cid = ref(""),
  duration = ref("timed"),
  until = ref<number | null>(null),
  clock = ref(Date.now());
const label = (p: string) => t("roles.perm_" + p.replace(/\./g, "_"));
const memberName = (id: string) =>
  props.members.find((m) => m.user_id === id)?.display_name || id;
const roleName = (id: string) =>
  model.value.roles.find((r) => r.id === id)?.name || id;
const scopeName = (id: string) =>
  id ? props.communities.find((v) => v.id === id)?.name || id : t("roles.all");
const deadline = (v: number) =>
  v ? new Date(v).toLocaleString() : t("roles.permanent");
const state = (g: BusinessGrant) =>
  g.state === "active" && g.expires_at_ms > 0 && g.expires_at_ms <= clock.value
    ? "expired"
    : g.state;
const roleOptions = computed(() =>
  model.value.roles
    .filter((r) => r.enabled)
    .map((r) => ({ value: r.id, label: r.name })),
);
const scopeOptions = computed(() => {
  const member = props.members.find((m) => m.user_id === uid.value);
  const visible = member?.community_ids?.length
    ? props.communities.filter((c) => member.community_ids.includes(c.id))
    : props.communities;
  return [
    { value: "", label: t("roles.all") },
    ...visible.map((c) => ({ value: c.id, label: c.name })),
  ];
});
async function load() {
  loading.value = true;
  try {
    model.value = await businessOverview();
  } catch (e) {
    error.value = t(businessError(e));
  } finally {
    loading.value = false;
  }
}
async function run(fn: () => Promise<unknown>) {
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await fn();
    granting.value = false;
    definition.value = false;
    window.dispatchEvent(new Event("sakura-business-roles"));
    await load();
  } catch (e) {
    error.value = t(businessError(e));
    granting.value = false;
    definition.value = false;
    await load();
  } finally {
    busy.value = false;
  }
}
function edit(r?: BusinessRole) {
  editing.value = r || null;
  name.value = r?.name || "";
  perms.value = [...(r?.permissions || [])];
  definition.value = true;
}
function saveRole() {
  const r = editing.value;
  return run(() =>
    updateBusiness(
      r ? "put" : "post",
      "business-roles" + (r ? "/" + r.id : ""),
      {
        version: r?.version || 0,
        name: name.value.trim(),
        permissions: perms.value,
      },
    ),
  );
}
function assign(g?: BusinessGrant) {
  target.value = g || null;
  rid.value = g?.role_id || roleOptions.value[0]?.value || "";
  uid.value = g?.user_id || "";
  cid.value = g?.community_id || "";
  duration.value = g && g.expires_at_ms === 0 ? "permanent" : "timed";
  until.value =
    g?.expires_at_ms && g.expires_at_ms > Date.now()
      ? g.expires_at_ms
      : Date.now() + 3600000;
  granting.value = true;
}
function saveGrant() {
  const old = model.value.grants.find(
    (g) =>
      g.role_id === rid.value &&
      g.user_id === uid.value &&
      g.community_id === cid.value,
  );
  return run(() =>
    updateBusiness("post", "business-grants", {
      role_id: rid.value,
      user_id: uid.value,
      community_id: cid.value,
      expires_at_ms: duration.value === "timed" ? until.value : 0,
      version: old?.version || 0,
    }),
  );
}
let timer: ReturnType<typeof setInterval> | undefined;
onMounted(() => {
  void load();
  timer = setInterval(() => (clock.value = Date.now()), 1000);
});
onBeforeUnmount(() => clearInterval(timer));
</script>
