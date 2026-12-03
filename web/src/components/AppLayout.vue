<template>
  <div class="app-layout" :class="{ 'is-collapsed': collapsed && !isMobile }">
    <a class="skip-link" href="#admin-content" @click.prevent="focusContent">跳到正文</a>

    <component
      :is="isMobile ? 'dialog' : 'aside'"
      id="admin-navigation"
      ref="navigation"
      class="app-sider"
      :aria-label="areaLabel"
      @close="handleDrawerClose"
      @click.self="closeMobileNavigation"
    >
      <div class="sider-inner">
        <div class="sider-header">
          <RouterLink :to="homePath" class="brand" :aria-label="'Sakura-Bot · ' + areaLabel" @click="handleNavigationClick($event, homePath)">
            <span class="logo-mark" aria-hidden="true">🌸</span>
            <span class="brand-copy">
              <strong>Sakura-Bot</strong>
              <small>{{ areaLabel }}</small>
            </span>
          </RouterLink>
          <button v-if="isMobile" type="button" class="header-action drawer-close" autofocus @click="closeMobileNavigation">
            <span class="close-icon" aria-hidden="true"></span>
            <span class="visually-hidden">关闭导航</span>
          </button>
        </div>

        <nav class="app-navigation" :aria-label="areaLabel">
          <div v-for="group in menuGroups" :key="group.key" class="navigation-group">
            <p v-if="group.label" class="group-label">{{ group.label }}</p>
            <ul class="navigation-list">
              <li v-for="item in group.items" :key="item.key">
                <n-tooltip placement="right" trigger="focus" :disabled="!collapsed || isMobile">
                  <template #trigger>
                    <RouterLink
                      :to="item.key"
                      class="navigation-link"
                      :aria-label="item.label"
                      :title="collapsed && !isMobile ? item.label : undefined"
                      @pointerenter="prefetchRoute(item.key)"
                      @focus="prefetchRoute(item.key)"
                      @click="handleNavigationClick($event, item.key)"
                    >
                      <component :is="item.icon" class="navigation-icon" aria-hidden="true" />
                      <span class="navigation-label">{{ item.label }}</span>
                      <n-badge v-if="item.key==='/billing' && unreadPayments>0" :value="unreadPayments" :max="99" />
                    </RouterLink>
                  </template>
                  {{ item.label }}
                </n-tooltip>
              </li>
            </ul>
          </div>
        </nav>

        <div class="sider-profile">
          <span class="profile-icon"><UserOutlined aria-hidden="true" /></span>
          <RouterLink v-if="session?.telegram_link_available" class="profile-label" to="/login?link_telegram=1" :title="t('auth.telegram.link')">
            {{ t("auth.telegram.link") }}
          </RouterLink>
          <span v-else class="profile-label">{{ session?.display_name || session?.username || "管理员" }}</span>
        </div>
      </div>
    </component>

    <div class="app-main">
      <header class="app-header">
        <div class="header-context">
          <button
            type="button"
            class="header-action nav-toggle"
            aria-controls="admin-navigation"
            :aria-haspopup="isMobile ? 'dialog' : undefined"
            :aria-expanded="isMobile ? drawerOpen : !collapsed"
            :aria-label="navigationAction"
            :title="navigationAction"
            @click="toggleNavigation"
          >
            <span class="menu-icon" aria-hidden="true"></span>
          </button>
          <div class="page-heading">
            <span class="header-group">{{ headerSubtitle }}</span>
            <span class="breadcrumb-divider" aria-hidden="true">/</span>
            <span class="header-title">{{ pageTitle }}</span>
          </div>
        </div>
        <div class="header-tools">
          <span
            v-if="session && !session.https"
            class="http-warn-chip"
            title="当前通过非 HTTPS 访问，仅推荐局域网/自部署调试；公网请启用 HTTPS 反代"
          >
            HTTP
          </span>
          <div
            class="status-chip"
            :class="{ online: botOnline }"
            title="后端健康状态，每 30 秒自动刷新"
          >
            <span class="status-dot" aria-hidden="true"></span>
            <span>{{ botOnline ? t("platform.header.status_online") : t("platform.header.status_offline") }}</span>
          </div>
          <select
            class="locale-select"
            :aria-label="t('platform.header.language')"
            :title="t('platform.header.language')"
            :value="locale"
            @change="handleLocaleChange"
          >
            <option v-for="item in locales" :key="item.code" :value="item.code">{{ item.label }}</option>
          </select>
          <button
            type="button"
            class="header-action theme-toggle"
            :aria-label="themeAction"
            :title="themeAction"
            @click="toggleDarkMode"
          >
            <component :is="isDark ? SunOutlined : MoonOutlined" aria-hidden="true" />
          </button>
          <button type="button" class="header-action logout-button" @click="handleLogout">{{ t("platform.header.logout") }}</button>
        </div>
      </header>

      <main id="admin-content" ref="content" class="app-content" tabindex="-1" :aria-label="pageTitle">
        <div role="status" aria-live="polite">
          <n-alert v-if="showLifecycleAlert" type="warning" class="mb-md">
            <template v-if="lifecycleNotices?.length">
              <div v-for="notice in lifecycleNotices" :key="notice.tenant_id" class="lifecycle-notice">
                {{ t(notice.status === "cooling" ? "life.member_cooling" : "life.member_deleting", { tenant: notice.tenant_name }) }}
                <template v-if="notice.status === 'cooling' && notice.deadline > 0">
                  {{ t("life.until", { date: lifecycleDate(notice.deadline) }) }}
                </template>
              </div>
            </template>
            <div v-else>{{ t("life.frozen") }}</div>
            <RouterLink to="/team">{{ t("team.title") }}</RouterLink>
          </n-alert>
        </div>
        <RouterView />
      </main>

      <footer class="app-footer">
        Sakura-Bot WebUI v{{ webuiVersion }} · 基于 AGPL-3.0 许可
      </footer>
    </div>
  </div>
</template>

<script setup lang="ts">
import { canAccessPlatformPage, platformStartPath, workspaceStartPath } from "@/router/platform-access";
import { isTenantPage } from "@/router/tenant-pages";
import { computed, nextTick, onMounted, onUnmounted, ref, watch, type Component } from "vue";
import {refreshPaymentUnread,unreadPayments,resetPaymentUnread} from "@/api/payments";
import { loadRouteLocation, useRoute, useRouter } from "vue-router";
import { useMessage } from "naive-ui";
import { version as webuiVersion } from "../../package.json";
import { logoutV1, useAuthSession } from "@/api/auth";
import apiClient from "@/api/client";
import { useI18n, type SupportedLocale } from "@/i18n";
import {
  AutoAwesomeOutlined,
  BarChartOutlined,
  BuildOutlined,
  ChannelOutlined,
  DashboardOutlined,
  DatabaseOutlined,
  LikeOutlined,
  MoonOutlined,
  ScheduleOutlined,
  SecurityOutlined,
  SunOutlined,
  SwapOutlined,
  TerminalOutlined,
  UserOutlined,
} from "./icons";

const router = useRouter();
const route = useRoute();
const props = defineProps<{ platform?: boolean }>();
function prefetchRoute(path: string) {
  void loadRouteLocation(router.resolve(path)).catch(() => undefined);
}
const { session, fetchSession } = useAuthSession();
const { locale, locales, setLocale, t } = useI18n();
const message = useMessage();
const areaLabel = computed(() => t(props.platform ? "platform.nav.admin" : "platform.nav.workspace"));
const homePath = computed(() =>
  (props.platform ? platformStartPath(session.value) : workspaceStartPath(session.value)) ?? "/",
);
const mobileViewport = window.matchMedia("(max-width: 760px)");
const isMobile = ref(mobileViewport.matches);
const navigation = ref<HTMLElement | null>(null);
const content = ref<HTMLElement | null>(null);
const collapsed = ref(false);
const drawerOpen = ref(false);
const botOnline = ref(false);
const isDark = ref(document.documentElement.classList.contains("dark"));
let healthTimer: ReturnType<typeof setInterval> | null = null;

interface LifecycleNotice {
  tenant_id: string;
  tenant_name: string;
  status: "cooling" | "deleting";
  deadline: number;
}

const lifecycleNotices = ref<LifecycleNotice[] | null>(null);
const noticeScope = computed(() => {
  const auth = session.value;
  if (props.platform || !auth?.authenticated || !auth.user_id || !auth.csrf_token || !auth.tenant_lifecycle_available) return "";
  return auth.user_id + "/" + (auth.tenant_id ?? "");
});
const showLifecycleAlert = computed(() => !props.platform && Boolean(
  lifecycleNotices.value?.length || (lifecycleNotices.value === null && session.value?.tenant_closing),
));
const lifecycleDate = (epoch: number) => new Date(epoch * 1000).toLocaleString(locale.value, {
  dateStyle: "medium",
  timeStyle: "short",
});
let lifecycleRequest: AbortController | undefined;

async function refreshLifecycleNotices() {
  if (!noticeScope.value || document.hidden || lifecycleRequest) return;
  const request = new AbortController();
  lifecycleRequest = request;
  try {
    const { data, status } = await apiClient.get<{ data?: { items: LifecycleNotice[] } }>("/v1/tenant/lifecycle/notices", {
      signal: request.signal,
      // A background notice check does not extend an expired access session.
      validateStatus: (code) => code === 200 || code === 401 || code === 403,
    });
    if (lifecycleRequest === request) {
      lifecycleNotices.value = status === 200 ? data.data?.items ?? [] : [];
    }
  } catch {
    // Keep the last confirmed notices through a temporary read failure.
  } finally {
    if (lifecycleRequest === request) lifecycleRequest = undefined;
  }
}

watch([noticeScope, () => session.value?.tenant_closing], () => {
  lifecycleRequest?.abort();
  lifecycleRequest = undefined;
  lifecycleNotices.value = null;
  void refreshLifecycleNotices();
}, { immediate: true });

function handleLocaleChange(event: Event) {
  const target = event.target as HTMLSelectElement | null;
  if (target?.value) {
    setLocale(target.value as SupportedLocale);
  }
}

interface MenuItemDef {
  key: string;
  label: string;
  header?: string;
  icon: Component;
}

interface MenuGroupDef {
  key: string;
  label?: string;
  items: MenuItemDef[];
}

const workspaceGroups = computed<MenuGroupDef[]>(() => [
  {
    key: "group-overview",
    label: t("platform.nav.overview"),
    items: [
      { key: "/", label: t("platform.nav.dashboard"), icon: DashboardOutlined },
      { key: "/stats", label: t("platform.nav.analytics"), icon: BarChartOutlined },
    ],
  },
  {
    key: "group-communities",
    label: t("platform.nav.communities"),
    items: [
      { key: "/communities", label: t("platform.nav.communities_chats"), icon: ChannelOutlined },
      { key: "/members", label: t("members.title"), icon: UserOutlined },
    ],
  },
  {
    key: "group-security",
    label: t("platform.nav.security"),
    items: [
      { key: "/security/queue", label: t("platform.nav.security_queue"), icon: SecurityOutlined },
      { key: "/security/policies", label: t("platform.nav.security_policies"), icon: SecurityOutlined },
      { key: "/security/ai-learning", label: t("platform.nav.security_ai_learning"), icon: AutoAwesomeOutlined },
    ],
  },
  {
    key: "group-content",
    label: t("platform.nav.content"),
    items: [
      { key: "/schedules", label: t("platform.nav.schedules"), icon: ScheduleOutlined },
      ...(session.value?.csrf_token ? [{ key: "/workflows", label: t("flows.title"), icon: SwapOutlined }] : []),
      { key: "/forwarding", label: t("platform.nav.forwarding"), icon: SwapOutlined },
      ...(session.value?.deploy_mode === "saas" ? [{ key: "/publishing", label: t("publishing.title"), icon: ScheduleOutlined }] : []),
      ...(session.value?.csrf_token ? [{ key: "/submissions", label: t("submission_review.title"), icon: ChannelOutlined }] : []),
      { key: "/interaction", label: t("platform.nav.interaction"), icon: LikeOutlined },
    ],
  },
  {
    key: "group-ai",
    label: t("platform.nav.ai_knowledge"),
    items: [
      { key: "/ai/models", label: t("platform.nav.ai_models"), icon: AutoAwesomeOutlined },
      ...(session.value?.csrf_token ? [{key:"/automation/agents",label:t("agent.title"),icon:AutoAwesomeOutlined}] : []),
      ...(session.value?.roles?.some(r=>r==="tenant_owner"||r==="tenant_admin") ? [{key:"/ai/shared",label:t("shared.ask"),icon:AutoAwesomeOutlined}] : []),
      { key: "/ai/assistant", label: t("platform.nav.ai_assistant"), icon: AutoAwesomeOutlined },
      { key: "/vector-store", label: t("platform.nav.vector_store"), icon: DatabaseOutlined },
      ...(session.value?.wiki_spaces_available ? [{key:"/knowledge/spaces",label:t("spaces.title"),icon:DatabaseOutlined}] : []),
      { key: "/wiki/admin", label: t("platform.nav.wiki_admin"), icon: AutoAwesomeOutlined },
    ],
  },
  {
    key: "group-settings",
    label: t("platform.nav.settings"),
    items: [
      ...(session.value?.legacy_admin_access || (session.value?.deploy_mode === "saas" && session.value?.roles?.some(r => r === "tenant_admin" || r === "tenant_owner"))
        ? [{ key: "/userbot", label: t("platform.nav.telegram_accounts"), icon: UserOutlined }] : []),
      ...(session.value?.csrf_token ? [{ key: "/team", label: t("team.title"), icon: UserOutlined }] : []),
      ...(session.value?.csrf_token ? [{ key: "/integrations", label: t("integrations.title"), icon: BuildOutlined }] : []),
      { key: "/billing", label: t("platform.nav.billing"), icon: BarChartOutlined },
    ],
  },
]);

const platformItems = computed<MenuItemDef[]>(() => [
  { key: "/admin/runtime", label: t("platform.nav.admin_runtime"), icon: BuildOutlined },
  { key: "/admin/telegram", label: t("webhook.title"), icon: BuildOutlined },
  { key: "/admin/operations", label: t("ops.title"), icon: BuildOutlined },
  { key: "/admin/tenants", label: t("platform.terms.title"), icon: UserOutlined },
  { key: "/admin/invites", label: t("platform.invites.title"), icon: UserOutlined },
  { key: "/admin/pricing", label: t("ai.pricing.title"), icon: BarChartOutlined },
  { key: "/admin/shared-knowledge", label: t("shared.review"), icon: DatabaseOutlined },
  { key: "/admin/commands", label: t("platform.nav.admin_commands"), icon: TerminalOutlined },
  { key: "/admin/break-glass", label: t("support.title"), icon: BuildOutlined },
]);

const menuGroups = computed<MenuGroupDef[]>(() => {
  const auth = session.value;
  if (props.platform) {
    return [
      { key: "switch-area", items: [{ key: workspaceStartPath(auth), label: t("platform.nav.back_to_workspace"), icon: SwapOutlined }] },
      { key: "group-platform", items: platformItems.value.filter(item =>
        canAccessPlatformPage(router.resolve(item.key).meta.platformAccess, auth),
      ) },
    ];
  }

  const groups = auth?.legacy_admin_access === false
    ? workspaceGroups.value.map(group => ({
        ...group,
        items: group.items.filter(item =>
          isTenantPage(item.key) || (item.key === "/wiki/admin" && auth.original_wiki_admin_access),
        ),
      })).filter(group => group.items.length > 0)
    : workspaceGroups.value;
  const platform = platformStartPath(auth);
  return platform
    ? [{ key: "switch-area", items: [{ key: platform, label: t("platform.nav.admin"), icon: SwapOutlined }] }, ...groups]
    : groups;
});

const currentGroup = computed(() => menuGroups.value.find((group) => group.items.some((item) => item.key === route.path)));
const currentItem = computed(() => currentGroup.value?.items.find((item) => item.key === route.path));
const pageTitle = computed(() => currentItem.value?.header ?? currentItem.value?.label ?? "Sakura-Bot");
const headerSubtitle = computed(() => currentGroup.value?.label ?? areaLabel.value);
const themeAction = computed(() => isDark.value ? "切换到浅色模式" : "切换到深色模式");
const navigationAction = computed(() => {
  if (isMobile.value) return "打开导航";
  return collapsed.value ? "展开侧栏" : "折叠侧栏";
});

function focusContent() {
  content.value?.focus();
}

function toggleNavigation() {
  const sidebar = navigation.value;
  if (!(sidebar instanceof HTMLDialogElement)) {
    collapsed.value = !collapsed.value;
    return;
  }
  sidebar.showModal();
  drawerOpen.value = true;
}

function closeMobileNavigation() {
  const sidebar = navigation.value;
  if (sidebar instanceof HTMLDialogElement && sidebar.open) sidebar.close();
  drawerOpen.value = false;
}

function handleDrawerClose() {
  const sidebar = navigation.value;
  if (sidebar instanceof HTMLDialogElement && !sidebar.open) drawerOpen.value = false;
}

function handleNavigationClick(event: MouseEvent, path: string) {
  if (!drawerOpen.value || path !== route.path) return;
  if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
  closeMobileNavigation();
  focusContent();
}

function handleViewportChange(event: MediaQueryListEvent) {
  closeMobileNavigation();
  isMobile.value = event.matches;
}

watch(() => route.path, async () => {
  if (!drawerOpen.value) return;
  closeMobileNavigation();
  await nextTick();
  focusContent();
});

async function handleLogout() {
  try {
    await logoutV1();
    void router.push("/login");
  } catch {
    message.error(t("auth.logout_failed"));
  }
}

function syncTheme(event: Event) {
  isDark.value = (event as CustomEvent<boolean>).detail;
}

function toggleDarkMode() {
  localStorage.setItem("sakura_bot_theme", isDark.value ? "light" : "dark");
  window.dispatchEvent(new Event("sakura-theme-preference"));
}

async function checkBotStatus() {
  try {
    const res = await fetch("/api/health/ready", { cache: "no-store" });
    botOnline.value = res.ok && (await res.json()).data?.status === "ready";
  } catch {
    botOnline.value = false;
  }
}

let paymentTimer:ReturnType<typeof setInterval>|undefined;
function pollPayments(){
  if(!props.platform && !document.hidden && session.value?.authenticated && session.value.roles?.some(r=>r==="tenant_owner"||r==="tenant_admin"))
    void refreshPaymentUnread().catch(()=>{});
  else unreadPayments.value=0;
}
watch([() => props.platform, () => session.value?.tenant_id],()=>{resetPaymentUnread();pollPayments()},{immediate:true});
onMounted(() => {
  paymentTimer=setInterval(pollPayments,60000);
  mobileViewport.addEventListener("change", handleViewportChange);
  window.addEventListener("theme-change", syncTheme);
  document.addEventListener("visibilitychange", refreshLifecycleNotices);
  void fetchSession();
  void checkBotStatus();
  healthTimer = setInterval(() => {
    void checkBotStatus();
    void refreshLifecycleNotices();
  }, 30_000);
});

onUnmounted(() => {
  clearInterval(paymentTimer);
  mobileViewport.removeEventListener("change", handleViewportChange);
  window.removeEventListener("theme-change", syncTheme);
  document.removeEventListener("visibilitychange", refreshLifecycleNotices);
  lifecycleRequest?.abort();
  lifecycleRequest = undefined;
  if (healthTimer !== null) clearInterval(healthTimer);
});
</script>

<style scoped>
.lifecycle-notice {
  overflow-wrap: anywhere;
}
:global(html:has(.app-layout)) {
  --app-bar-height: 64px;
  scroll-padding-block-start: var(--app-bar-height);
}

.app-layout {
  --sidebar-width: 232px;
  --shell-selected: var(--sb-accent-container, var(--sb-accent-soft));
  --shell-on-selected: var(--sb-on-accent-container, var(--sb-accent));
  display: grid;
  grid-template-columns: var(--sidebar-width) minmax(0, 1fr);
  min-height: 100vh;
  min-height: 100dvh;
  color: var(--sb-text);
  background: var(--sb-bg);
}

.app-layout.is-collapsed { --sidebar-width: 76px; }

.skip-link {
  position: fixed;
  inset: 8px auto auto 8px;
  z-index: 30;
  padding: 10px 16px;
  border-radius: var(--sb-radius-pill);
  color: var(--sb-on-accent);
  background: var(--sb-accent);
  transform: translateY(-150%);
}

.skip-link:focus { transform: none; }

.app-sider {
  position: sticky;
  top: 0;
  align-self: start;
  height: 100vh;
  height: 100dvh;
  border-inline-end: 1px solid var(--sb-border);
  background: var(--sb-surface);
}

.sider-inner {
  display: flex;
  flex-direction: column;
  height: 100%;
  padding: 16px 12px 12px;
}

.sider-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  min-height: 48px;
  padding-inline: 4px;
}

.brand {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
  color: inherit;
  text-decoration: none;
}

.logo-mark,
.profile-icon {
  display: grid;
  flex: none;
  place-items: center;
  color: var(--shell-on-selected);
  background: var(--shell-selected);
}

.logo-mark {
  width: 42px;
  height: 42px;
  border-radius: var(--sb-radius);
  font-size: 20px;
  line-height: 1;
}

.brand-copy {
  display: grid;
  gap: 3px;
  white-space: nowrap;
}

.brand-copy strong { font-size: 16px; line-height: 1.1; }
.brand-copy small { color: var(--sb-text-2); font-size: 12px; line-height: 1.2; }

.app-navigation {
  min-height: 0;
  flex: 1;
  overflow-y: auto;
  overscroll-behavior: contain;
  margin-block: 14px 8px;
  padding: 2px;
  scrollbar-width: thin;
}

.navigation-group + .navigation-group { margin-top: 11px; }

.group-label {
  padding: 0 12px 5px;
  color: var(--sb-text-2);
  font-size: 12px;
  font-weight: 600;
}

.navigation-list { display: grid; gap: 2px; list-style: none; }

.navigation-link {
  display: flex;
  align-items: center;
  gap: 12px;
  min-height: 40px;
  padding: 7px 12px;
  border-radius: var(--sb-radius-pill);
  color: var(--sb-text-2);
  font-size: 14px;
  font-weight: 500;
  text-decoration: none;
  transition: background-color 150ms ease, color 150ms ease;
}

.navigation-link:hover { color: var(--sb-text); background: var(--sb-surface-2); }

.navigation-link[aria-current="page"] {
  color: var(--shell-on-selected);
  background: var(--shell-selected);
  font-weight: 650;
}

.navigation-link:focus-visible, .header-action:focus-visible, .brand:focus-visible {
  outline: 2px solid var(--sb-accent);
  outline-offset: -2px;
}

.navigation-icon { flex: none; font-size: 19px; }

.sider-profile {
  display: flex;
  align-items: center;
  gap: 10px;
  min-height: 52px;
  padding: 12px 9px 0;
  border-top: 1px solid var(--sb-border);
  color: var(--sb-text);
  font-size: 13px;
  font-weight: 600;
}

.profile-icon { width: 36px; height: 36px; border-radius: 50%; font-size: 18px; }

.is-collapsed .sider-header, .is-collapsed .sider-profile {
  justify-content: center;
  padding-inline: 0;
}

.is-collapsed :is(.brand-copy, .group-label, .navigation-label, .profile-label) { display: none; }
.is-collapsed .navigation-link { justify-content: center; min-height: 38px; padding-inline: 0; }
.is-collapsed .navigation-group + .navigation-group { margin-top: 6px; }

.app-main { display: flex; flex-direction: column; min-width: 0; }

.app-header {
  position: sticky;
  top: 0;
  z-index: 20;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  min-height: var(--app-bar-height);
  padding: 0 clamp(16px, 3vw, 32px);
  border-bottom: 1px solid var(--sb-border);
  background: var(--sb-surface);
}

.header-context, .header-tools, .page-heading { display: flex; align-items: center; }
.header-context { min-width: 0; gap: 12px; }
.header-tools { flex: none; gap: 8px; }
.page-heading { min-width: 0; gap: 10px; }

.header-group, .breadcrumb-divider {
  color: var(--sb-text-2);
  font-size: 13px;
  white-space: nowrap;
}

.header-title {
  overflow: hidden;
  color: var(--sb-text);
  font-size: 15px;
  font-weight: 650;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.header-action {
  display: inline-grid;
  flex: none;
  place-items: center;
  width: 44px;
  height: 44px;
  padding: 0;
  border: 0;
  border-radius: var(--sb-radius-pill);
  color: var(--sb-text-2);
  background: transparent;
  font-size: 19px;
  cursor: pointer;
  transition: background-color 150ms ease, color 150ms ease;
}

.header-action:hover { color: var(--sb-text); background: var(--sb-surface-2); }

.theme-toggle {
  border: 1px solid var(--sb-border);
}

.locale-select {
  height: 34px;
  padding: 0 10px;
  border: 1px solid var(--sb-border);
  border-radius: var(--sb-radius-pill);
  background: var(--sb-surface);
  color: var(--sb-text);
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
}

.locale-select:hover {
  background: var(--sb-surface-2);
}

.logout-button {
  width: auto;
  min-width: 48px;
  padding-inline: 10px;
  font-size: 13px;
  font-weight: 600;
  white-space: nowrap;
}

.menu-icon {
  width: 17px;
  height: 2px;
  border-radius: 1px;
  background: currentColor;
  box-shadow: 0 -5px currentColor, 0 5px currentColor;
}

.close-icon {
  position: relative;
  width: 18px;
  height: 18px;
}

.close-icon::before, .close-icon::after {
  position: absolute;
  top: 8px;
  right: 0;
  left: 0;
  height: 2px;
  border-radius: 1px;
  background: currentColor;
  content: "";
  transform: rotate(45deg);
}

.close-icon::after { transform: rotate(-45deg); }

.visually-hidden {
  position: absolute;
  width: 1px;
  height: 1px;
  overflow: hidden;
  clip-path: inset(50%);
  white-space: nowrap;
}

.status-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-height: 30px;
  padding: 4px 10px;
  border-radius: var(--sb-radius-pill);
  color: var(--sb-error);
  background: var(--sb-error-soft);
  font-size: 12px;
  font-weight: 650;
  white-space: nowrap;
}

.status-chip.online { color: var(--sb-success); background: var(--sb-success-soft); }

.http-warn-chip {
  display: inline-flex;
  align-items: center;
  min-height: 26px;
  padding: 2px 8px;
  border-radius: var(--sb-radius-pill);
  color: var(--sb-warning);
  background: var(--sb-warning-soft);
  font-size: 11px;
  font-weight: 700;
}

.status-dot { width: 7px; height: 7px; border-radius: 50%; background: currentColor; }

.app-content {
  flex: 1;
  min-width: 0;
  padding: clamp(16px, 3vw, 32px);
}

.app-content:focus { outline: none; }

.app-footer {
  display: grid;
  min-height: 44px;
  padding: 10px 16px;
  place-items: center;
  border-top: 1px solid var(--sb-border);
  color: var(--sb-text-2);
  font-size: 12px;
  text-align: center;
}

@media (max-width: 760px) {
  :global(html:has(.app-layout)) { --app-bar-height: 60px; }
  .app-layout { display: block; }
  .app-main { min-height: 100vh; min-height: 100dvh; }
  .app-header { padding-inline: 10px; }
  .header-context { gap: 4px; }
  .header-tools { gap: 4px; }
  .header-group, .breadcrumb-divider { display: none; }

  dialog.app-sider {
    position: fixed;
    inset: 0 auto 0 0;
    width: min(304px, 88vw);
    max-width: none;
    max-height: none;
    margin: 0;
    padding: 0;
    overflow: hidden;
    border: 0;
    border-radius: 0 var(--sb-radius-xl, var(--sb-radius-l)) var(--sb-radius-xl, var(--sb-radius-l)) 0;
    color: var(--sb-text);
    box-shadow: var(--sb-shadow-1);
  }

  :global(html:has(#admin-navigation:modal)) { overflow: hidden; }
  dialog.app-sider::backdrop { background: rgb(0 0 0 / 48%); }
  .sider-inner { padding-block: max(16px, env(safe-area-inset-top)) max(12px, env(safe-area-inset-bottom)); }
  .sider-header { padding-inline: 4px 0; }
  .navigation-link { min-height: 44px; }
}

@media (prefers-reduced-motion: reduce) {
  .navigation-link, .header-action { transition: none; }
}
</style>
