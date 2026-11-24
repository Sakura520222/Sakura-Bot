import { createRouter, createWebHistory } from "vue-router";
import { appRoutes } from "./routes.ts";

const router = createRouter({
  history: createWebHistory(),
  // 前进/后退恢复滚动位置；普通导航回顶部；目录锚点跳转到对应元素（Wiki TOC 深链）
  scrollBehavior: (to, _from, savedPosition) =>
    savedPosition ?? (to.hash ? { el: to.hash } : { top: 0 }),
  routes: appRoutes,
});

// 路由守卫 - 检查认证
router.beforeEach((to, _from, next) => {
  const token = localStorage.getItem("sakura_bot_token");
  if (to.meta.public) {
    next();
    return;
  }
  // 没有 token 直接跳转登录
  if (!token) {
    const proposal = to.query.proposal;
    next(
      to.name === "WikiAdmin" && typeof proposal === "string" && /^[a-f0-9]{32}$/.test(proposal)
        ? { name: "Login", query: { wiki_proposal: proposal } }
        : "/login",
    );
    return;
  }
  // token 存在则放行，401 由 API 拦截器处理
  next();
});

export default router;
