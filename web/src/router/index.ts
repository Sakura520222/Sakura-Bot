import { isTenantPage } from "./tenant-pages";
import { createRouter, createWebHistory, loadRouteLocation } from "vue-router";
import { fetchSession } from "../api/auth";
import { preloadLocale } from "../i18n";
import { appRoutes } from "./routes.ts";

const router = createRouter({
  history: createWebHistory(),
  // 前进/后退恢复滚动位置；普通导航回顶部；目录锚点跳转到对应元素（Wiki TOC 深链）
  scrollBehavior: (to, _from, savedPosition) =>
    savedPosition ?? (to.hash ? { el: to.hash } : { top: 0 }),
  routes: appRoutes,
});

// P1 路由守卫：以服务端 HttpOnly Cookie 会话（/api/v1/auth/session）为权威真相源，
// 并对 /admin/* 强制校验 platform_owner 权限。
router.beforeEach(async (to) => {
  const catalog = preloadLocale().catch(() => undefined);
  if (!to.matched.some((record) => record.name === "PublicWiki")) {
    // Start the shared providers while the router checks the session and resolves the view.
    void import("../components/AdminProviders.vue").catch(() => undefined);
  }
  if (to.meta.public) {
    void loadRouteLocation(to).catch(() => undefined);
    await catalog;
    return true;
  }
  try {
    const session = await fetchSession();
    if (!session.authenticated) {
      const proposal = to.query.proposal;
      return to.name === "WikiAdmin" && typeof proposal === "string" && /^[a-f0-9]{32}$/.test(proposal)
        ? { name: "Login", query: { wiki_proposal: proposal } }
        : "/login";
    }
    if (to.meta.requiresPlatformOwner && !session.is_platform_owner && !(to.name === "AdminOperations" && session.can_confirm_channel_mappings)) {
      return "/";
    }
    if (to.meta.requiresSupportOperator && !session.break_glass_operator) return "/communities";
    if (session.legacy_admin_access === false && !isTenantPage(to.path) && !(to.name==="WikiAdmin" && session.original_wiki_admin_access)) return "/communities";
    void loadRouteLocation(to).catch(() => undefined);
    await catalog;
    return true;
  } catch {
    return "/login";
  }
});

export default router;
