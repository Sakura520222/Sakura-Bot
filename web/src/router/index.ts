import { isTenantPage } from "./tenant-pages";
import { createRouter, createWebHistory, loadRouteLocation } from "vue-router";
import { fetchSession } from "../api/auth";
import { preloadLocale } from "../i18n";
import { appRoutes } from "./routes.ts";
import { canAccessPlatformPage, platformStartPath, workspaceStartPath } from "./platform-access";

const router = createRouter({
  history: createWebHistory(),
  // 前进/后退恢复滚动位置；普通导航回顶部；目录锚点跳转到对应元素（Wiki TOC 深链）
  scrollBehavior: (to, _from, savedPosition) =>
    savedPosition ?? (to.hash ? { el: to.hash } : { top: 0 }),
  routes: appRoutes,
});

// Route access follows the permissions reported by the server session.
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
    if (to.name === "PlatformAdmin") return platformStartPath(session) ?? workspaceStartPath(session);
    if (to.meta.adminArea) {
      if (!canAccessPlatformPage(to.meta.platformAccess, session)) return workspaceStartPath(session);
    } else if (session.legacy_admin_access === false && !isTenantPage(to.path) && !(to.name === "WikiAdmin" && session.original_wiki_admin_access)) {
      return "/communities";
    }
    void loadRouteLocation(to).catch(() => undefined);
    await catalog;
    return true;
  } catch {
    return "/login";
  }
});

export default router;
