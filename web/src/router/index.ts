import { createRouter, createWebHistory } from "vue-router";
import { fetchSession } from "../api/auth";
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
  if (to.meta.public) {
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
    if (to.meta.requiresPlatformOwner && !session.is_platform_owner) {
      return "/";
    }
    return true;
  } catch {
    // 后端暂不可达时：仅在本地存在历史令牌时放行（由接口层提示网络错误），否则回登录页。
    if (localStorage.getItem("sakura_bot_token")) {
      return true;
    }
    return "/login";
  }
});

export default router;
