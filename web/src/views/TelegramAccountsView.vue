<template>
  <div class="accounts-page">
    <section v-if="hostedAdmin">
      <h2>{{ t("platform.nav.telegram_accounts") }}</h2>
      <n-card :title="t('custom.title')" size="small">
        <template #header-extra>
          <n-button v-if="enabled && eligible" type="primary" size="small" @click="open()">{{ t("custom.add") }}</n-button>
        </template>
        <n-space vertical>
          <n-alert v-if="error" type="error">{{ error }} <n-button text @click="load">{{ t("onboarding.retry") }}</n-button></n-alert>
          <n-spin v-if="!ready && !error" />
          <template v-if="ready">
            <n-alert v-if="!enabled" type="info">{{ t("custom.unavailable") }}</n-alert>
            <n-alert v-else-if="!eligible" type="info">{{ t("custom.plan") }}</n-alert>
            <n-empty v-if="enabled && !items.length" :description="t('custom.empty')" />
            <div v-for="bot in items" :key="bot.id" class="bot-row">
              <div>
                <strong>{{ bot.display_name || bot.username }}</strong>
                <span>@{{ bot.username }}</span>
                <small v-if="bot.last_error">{{ t("custom.error." + bot.last_error) }}
                  <template v-if="bot.next_retry"> · {{ t("custom.retry") }} {{ new Date(bot.next_retry).toLocaleTimeString() }}</template>
                </small>
              </div>
              <n-space align="center" size="small">
                <n-tag size="small" :bordered="false" :type="bot.status === 'active' ? 'success' : 'default'">
                  {{ t("custom.state." + bot.status) }}
                </n-tag>
                <n-button v-if="eligible && bot.status !== 'disabling'" size="small" :disabled="busy" @click="open(bot)">
                  {{ t(bot.status === "disabled" ? "custom.enable" : "custom.rotate") }}
                </n-button>
                <n-popconfirm v-if="bot.status === 'active' || bot.status === 'pending'" @positive-click="disable(bot)">
                  <template #trigger><n-button size="small" type="error" secondary :disabled="busy">{{ t("custom.disable") }}</n-button></template>
                  {{ t("custom.disable_confirm", { bot: "@" + bot.username }) }}
                </n-popconfirm>
              </n-space>
            </div>
            <router-link v-if="items.some(bot => bot.status === 'active')" to="/communities?tab=managed">
              {{ t("custom.bind_action") }}
            </router-link>
          </template>
        </n-space>
      </n-card>
    </section>
    <UserBotView v-if="session?.legacy_admin_access" />
    <HostedUserBotsPanel v-if="hostedAdmin || (session?.deploy_mode === 'saas' && session?.is_platform_owner)" :manage-accounts="!!hostedAdmin" />
    <EdgeRelayPanel v-if="hostedAdmin" />
    <n-empty v-if="!hostedAdmin && !session?.legacy_admin_access" :description="t('custom.denied')" />
    <n-modal v-model:show="modal" preset="card" class="bot-dialog"
      :title="editing ? '@' + editing.username : t('custom.add')" @after-leave="token = ''">
      <n-form @submit.prevent="save">
        <n-form-item label="Bot Token">
          <n-input v-model:value="token" type="password" :input-props="{ autocomplete: 'off', spellcheck: false }" />
        </n-form-item>
        <n-alert type="info">{{ t("custom.takeover") }}</n-alert>
        <n-alert v-if="modalError" type="error">{{ modalError }}</n-alert>
        <div class="bot-submit">
          <n-button attr-type="submit" type="primary" :disabled="!token.trim()" :loading="busy">{{ t("custom.activate") }}</n-button>
        </div>
      </n-form>
    </n-modal>
  </div>
</template>
<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from "vue";
import { isAxiosError } from "axios";
import { useAuthSession } from "@/api/auth";
import { configureCustomBot, disableCustomBot, listCustomBots, type CustomBot } from "@/api/custom-bots";
import { useI18n } from "@/i18n";
import EdgeRelayPanel from "./EdgeRelayPanel.vue";
import HostedUserBotsPanel from "./HostedUserBotsPanel.vue";
import UserBotView from "./UserBotView.vue";

const { t } = useI18n();
const { session } = useAuthSession();
const hostedAdmin = computed(() => session.value?.deploy_mode === "saas" && !!session.value.csrf_token
  && session.value.roles?.some(role => role === "tenant_admin" || role === "tenant_owner"));
const items = ref<CustomBot[]>([]);
const enabled = ref(false), eligible = ref(false), ready = ref(false);
const busy = ref(false), modal = ref(false), token = ref(""), error = ref(""), modalError = ref("");
const editing = ref<CustomBot>();
let disposed = false;
let timer: ReturnType<typeof setTimeout>;
let requestVersion = 0;

function message(err: unknown) {
  return isAxiosError(err) ? err.response?.data?.message ?? t("custom.failed") : t("custom.failed");
}
async function load() {
  const version = ++requestVersion;
  clearTimeout(timer);
  try {
    const data = await listCustomBots();
    if (disposed || version !== requestVersion) return;
    enabled.value = data.enabled;
    eligible.value = data.eligible;
    items.value = data.items;
    ready.value = true;
    error.value = "";
    if (data.items.some(bot => bot.status === "pending" || bot.status === "disabling")) {
      timer = setTimeout(load, 5000);
    }
  } catch (err) {
    if (!disposed && version === requestVersion) error.value = message(err);
  }
}
function open(bot?: CustomBot) {
  editing.value = bot;
  modalError.value = "";
  token.value = "";
  modal.value = true;
}
async function save() {
  if (busy.value || !token.value.trim()) return;
  busy.value = true;
  try {
    await configureCustomBot(token.value.trim(), editing.value);
    token.value = "";
    modal.value = false;
    await load();
  } catch (err) {
    modalError.value = message(err);
  } finally {
    busy.value = false;
  }
}
async function disable(bot: CustomBot) {
  if (busy.value) return;
  busy.value = true;
  try {
    await disableCustomBot(bot);
    await load();
  } catch (err) {
    error.value = message(err);
  } finally {
    busy.value = false;
  }
}
onMounted(() => { if (hostedAdmin.value) void load(); });
onUnmounted(() => { disposed = true; clearTimeout(timer); });
</script>
<style scoped>
.accounts-page { display: grid; gap: 16px; }
.accounts-page h2 { margin: 0 0 12px; color: var(--sb-text); font-size: clamp(24px, 2.5vw, 30px); }
.bot-row { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 8px 16px; padding: 10px 0; }
.bot-row + .bot-row { border-top: 1px solid var(--n-border-color); }
.bot-row strong, .bot-row span, .bot-row small { display: block; overflow-wrap: anywhere; }
.bot-row small { color: var(--sb-text-3); }
.bot-submit { display: flex; justify-content: flex-end; margin-top: 16px; }
:global(.bot-dialog) { width: min(460px, calc(100vw - 24px)); }
</style>
