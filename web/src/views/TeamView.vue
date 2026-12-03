<template>
  <div class="team-page">
    <h2 class="page-title">{{ t("team.title") }}</h2>
    <n-alert v-if="error" type="error" closable @close="error = ''">{{ error }}</n-alert>
    <n-alert v-if="!session?.csrf_token" type="info">{{ t("team.sign_in") }}</n-alert>
    <template v-else>
      <TenantLifecyclePanel v-if="session.tenant_lifecycle_available" :key="session.tenant_id" :tenant-id="session.tenant_id ?? ''"/>
      <SupportOwnerPanel v-if="session.break_glass_available && owner && session.tenant_id" :key="'support-'+session.tenant_id" :tenant="session.tenant_id"/>
      <BusinessRolesPanel v-if="owner && session.business_roles_available && overview" :key="'roles-'+session.tenant_id" :members="overview.members" :communities="communities"/>
      <n-card :title="t('team.account')" size="small">
        <n-space vertical>
          <n-text depth="3">{{ t("team.username") }} · {{ session.username }}</n-text>
          <n-select :value="session.tenant_id" :options="tenantOptions" :disabled="busy" @update:value="switchTenant" />
          <div v-for="inv in incoming" :key="inv.id" class="team-row">
            <div><strong>{{ inv.tenant_name }}</strong><small>{{ inv.inviter }} · {{ roleLabel(inv.role) }} · {{ t("team.expires") }} {{ inv.expires_at }} UTC</small></div>
            <n-space>
              <n-button size="small" type="primary" :disabled="busy" @click="run(() => respondInvite(inv.id,true))">{{ t("team.accept") }}</n-button>
              <n-button size="small" :disabled="busy" @click="run(() => respondInvite(inv.id,false))">{{ t("team.decline") }}</n-button>
            </n-space>
          </div>
        </n-space>
      </n-card>
      <n-card :title="t('team.communities')" size="small">
        <template #header-extra><n-button v-if="tenantAdmin" size="small" @click="editCommunity()">{{ t("team.create_community") }}</n-button></template>
        <div v-for="c in communities" :key="c.id" class="team-row">
          <div><strong>{{ c.name }}</strong><small>{{ c.slug }} · {{ c.locale }}</small></div>
          <n-button v-if="tenantAdmin || communityRoles[c.id] === 'community_admin'" size="small" @click="editCommunity(c)">{{ t("team.edit") }}</n-button>
        </div>
      </n-card>
      <n-card v-if="owner && overview" :title="t('team.members')" size="small">
        <template #header-extra><n-button size="small" type="primary" @click="editAssignment()">{{ t("team.invite") }}</n-button></template>
        <div v-for="member in overview.members" :key="member.user_id" class="team-row">
          <div><strong>{{ member.display_name }}</strong><small>{{ member.username }} · {{ roleLabel(member.role) }} {{ scopes(member.community_ids) }}</small></div>
          <n-space v-if="member.role !== 'tenant_owner'">
            <n-button size="small" :disabled="busy" @click="editAssignment(member)">{{ t("team.edit") }}</n-button>
            <n-popconfirm @positive-click="run(() => transferTeam(member.user_id))">
              <template #trigger><n-button size="small" :disabled="busy">{{ t("team.transfer") }}</n-button></template>
              {{ t("team.confirm_transfer",{ user: member.username }) }}
            </n-popconfirm>
            <n-popconfirm @positive-click="run(() => removeMember(member.user_id))">
              <template #trigger><n-button size="small" type="error" secondary :disabled="busy">{{ t("team.remove") }}</n-button></template>
              {{ t("team.confirm_remove",{ user: member.username }) }}
            </n-popconfirm>
          </n-space>
        </div>
        <template v-if="overview.invitations.length">
          <n-divider>{{ t("team.pending") }}</n-divider>
          <div v-for="inv in overview.invitations" :key="inv.id" class="team-row">
            <div><strong>{{ inv.target }}</strong><small>{{ roleLabel(inv.role) }} {{ scopes(inv.community_ids) }}</small></div>
            <n-button size="small" :disabled="busy" @click="run(() => cancelInvite(inv.id))">{{ t("team.cancel_invite") }}</n-button>
          </div>
        </template>
        <n-collapse v-if="overview.events.length" class="team-history">
          <n-collapse-item :title="t('team.activity')" name="history">
            <div v-for="event in overview.events" :key="event.id" class="team-row">
              <div><strong>{{ t('team.event.'+event.action) }}</strong><small>{{ memberName(event.actor_id) }} · {{ memberName(event.target_id) }}</small></div>
              <small>{{ event.created_at }} UTC</small>
            </div>
          </n-collapse-item>
        </n-collapse>
      </n-card>
      <OperationAuditPanel v-if="session.authenticated && session.deploy_mode === 'saas' && tenantAdmin && session.user_id && session.tenant_id"
        :key="'audit-'+session.user_id+'-'+session.tenant_id" :tenant-id="session.tenant_id" />
    </template>

    <n-modal v-model:show="showGrant" preset="card" class="team-dialog" :title="editing ? t('team.edit') : t('team.invite')">
      <n-form @submit.prevent="submitGrant">
        <n-form-item :label="t('team.username')"><n-input v-model:value="username" :disabled="!!editing" :maxlength="64" /></n-form-item>
        <n-form-item :label="t('team.role')"><n-select v-model:value="role" :options="roleOptions" /></n-form-item>
        <n-form-item v-if="role !== 'tenant_admin'" :label="t('team.scope')">
          <n-select v-model:value="scopeIDs" multiple :options="communityOptions" />
        </n-form-item>
        <n-text v-if="role === 'auditor'" depth="3">{{ t("team.auditor_hint") }}</n-text>
        <n-alert v-if="dialogError" type="error">{{ dialogError }}</n-alert>
        <n-space justify="end"><n-button attr-type="submit" type="primary" :loading="busy" :disabled="!grantValid">{{ t("team.save") }}</n-button></n-space>
      </n-form>
    </n-modal>

    <n-modal v-model:show="showCommunity" preset="card" class="team-dialog" :title="editingID ? t('team.edit') : t('team.create_community')">
      <n-form @submit.prevent="submitCommunity">
        <n-form-item :label="t('team.name')"><n-input v-model:value="draft.name" :maxlength="128" /></n-form-item>
        <n-form-item :label="t('team.slug')"><n-input v-model:value="draft.slug" :disabled="!!editingID" placeholder="community-name" :maxlength="63" /></n-form-item>
        <n-form-item :label="t('platform.header.language')"><n-select v-model:value="draft.locale" :options="localeOptions" /></n-form-item>
        <n-form-item :label="t('team.policy')"><n-select v-model:value="draft.telegram_admin_sync_policy" :options="policyOptions" /></n-form-item>
        <n-alert v-if="dialogError" type="error">{{ dialogError }}</n-alert>
        <n-space justify="end"><n-button attr-type="submit" type="primary" :loading="busy" :disabled="!draft.name.trim() || !draft.slug.trim()">{{ t("team.save") }}</n-button></n-space>
      </n-form>
    </n-modal>
  </div>
</template>
<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { isAxiosError } from "axios";
import { useAuthSession } from "@/api/auth";
import OperationAuditPanel from "@/components/OperationAuditPanel.vue";
import TenantLifecyclePanel from "@/views/team/TenantLifecyclePanel.vue";
import BusinessRolesPanel from "./team/BusinessRolesPanel.vue";
import SupportOwnerPanel from "@/views/team/SupportOwnerPanel.vue";
import { listCommunities, type Community } from "@/api/onboarding";
import { cancelInvite, changeMember, inviteMember, myTeams, removeMember, respondInvite, saveCommunity, switchTeam, teamOverview, transferTeam, type CommunityEdit, type Invitation, type Member, type Membership, type TeamOverview, type TeamRole } from "@/api/team";
import { useI18n } from "@/i18n";

const {session,fetchSession}=useAuthSession();
const {t,locales,locale}=useI18n();
const busy=ref(false), error=ref(""), dialogError=ref("");
const memberships=ref<Membership[]>([]), incoming=ref<Invitation[]>([]);
const communities=ref<Community[]>([]), communityRoles=ref<Record<string,string>>({});
const overview=ref<TeamOverview|null>(null);
const owner=computed(()=>session.value?.roles?.includes("tenant_owner")===true);
const tenantAdmin=computed(()=>owner.value || session.value?.roles?.includes("tenant_admin"));
const roleLabel=(r:TeamRole)=>t("team.role."+r);
const scopes=(ids:string[]|null)=>ids?.map(id=>communities.value.find(c=>c.id===id)?.name??id).join(", ")??"";
const memberName=(id:string)=>overview.value?.members.find(m=>m.user_id===id)?.username??id;
const tenantOptions=computed(()=>memberships.value.map(m=>({label:m.name+" · "+roleLabel(m.role),value:m.tenant_id})));
const communityOptions=computed(()=>communities.value.map(c=>({label:c.name,value:c.id})));
const localeOptions=locales.map(item=>({label:item.label,value:item.code}));
const policyOptions=computed(()=>[{value:"sync_moderator",label:t("team.policy_sync")},{value:"strict_webui_only",label:t("team.policy_strict")}]);
const roles:TeamRole[]=["tenant_admin","community_admin","moderator","operator","analyst","auditor"];
const roleOptions=computed(()=>roles.map(value=>({value,label:roleLabel(value)})));

const showGrant=ref(false), editing=ref<Member|null>(null), username=ref(""), role=ref<TeamRole>("analyst"), scopeIDs=ref<string[]>([]);
const grantValid=computed(()=>username.value.trim()!=="" && (role.value==="tenant_admin" || role.value==="auditor" || scopeIDs.value.length>0));
const showCommunity=ref(false), editingID=ref("");
function emptyCommunity(): CommunityEdit { return {name:"",slug:"",locale:locale.value,telegram_admin_sync_policy:"sync_moderator"}; }
const draft=ref<CommunityEdit>(emptyCommunity());

function editCommunity(c?:Community){
  dialogError.value="";editingID.value=c?.id??"";
  draft.value=c?{name:c.name,slug:c.slug,locale:c.locale,telegram_admin_sync_policy:c.telegram_admin_sync_policy}:emptyCommunity();
  showCommunity.value=true;
}
function editAssignment(m?:Member){
  dialogError.value="";editing.value=m??null;username.value=m?.username??"";role.value=m?.role??"analyst";
  scopeIDs.value=[...(m?.community_ids??[])];showGrant.value=true;
}
async function load(){
  await fetchSession(true);
  if(!session.value?.csrf_token)return;
  const [state,assets,team]=await Promise.all([myTeams(),listCommunities(),owner.value?teamOverview():null]);
  memberships.value=state.memberships;incoming.value=state.invitations;
  overview.value=team;communities.value=assets.items;communityRoles.value=assets.community_roles??{};
}
function failure(e:unknown){return isAxiosError(e)?e.response?.data?.message??t("team.failed"):t("team.failed");}
async function run(action:()=>Promise<void>,close?:()=>void){
  if(busy.value)return;
  busy.value=true;error.value="";dialogError.value="";
  try{await action();close?.();await load();}
  catch(e){if(showGrant.value||showCommunity.value)dialogError.value=failure(e);else error.value=failure(e);}
  finally{busy.value=false;}
}
function submitGrant(){if(!grantValid.value)return;const assignment={role:role.value,community_ids:role.value==="tenant_admin"?[]:scopeIDs.value};
  void run(()=>editing.value?changeMember(editing.value.user_id,assignment):inviteMember(username.value.trim(),assignment),()=>{showGrant.value=false;});}
function submitCommunity(){void run(()=>saveCommunity(editingID.value,draft.value),()=>{showCommunity.value=false;});}
function switchTenant(id:string){void run(async()=>{await switchTeam(id);window.location.replace("/team");});}
onMounted(async()=>{try{await load();}catch(e){error.value=failure(e);}});
</script>
<style scoped>
.team-page{display:grid;gap:16px}
.page-title{margin:0;font-size:clamp(24px,2.5vw,30px);color:var(--sb-text)}
.team-row{display:flex;align-items:center;justify-content:space-between;flex-wrap:wrap;gap:8px 16px;padding:10px 0}
.team-row+.team-row{border-top:1px solid var(--n-border-color)}
.team-row strong,.team-row small{display:block;overflow-wrap:anywhere}
.team-row small{color:var(--n-text-color-3)}
.team-history{margin-top:12px}
:global(.team-dialog){width:min(480px,calc(100vw - 24px))}
</style>
