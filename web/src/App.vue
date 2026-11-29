<template>
  <StartupStatus v-if="!route.matched.length" :failed="startupFailed" />
  <RouterView v-else-if="isWiki" />
  <AdminProviders v-else class="sakura-admin"><RouterView /></AdminProviders>
</template>

<script setup lang="ts">
import { computed, defineAsyncComponent, h, onUnmounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import StartupStatus from "./components/StartupStatus.vue";

const route = useRoute();
const isWiki = computed(() => route.matched.some((record) => record.name === "PublicWiki"));
const startupFailed = ref(false);
const removeErrorListener = useRouter().onError(() => {
  if (!route.matched.length) startupFailed.value = true;
});
onUnmounted(removeErrorListener);
const AdminProviders = defineAsyncComponent({
  loader: () => import("./components/AdminProviders.vue"),
  loadingComponent: StartupStatus,
  errorComponent: () => h(StartupStatus, { failed: true }),
  delay: 0,
});
</script>

<style>
/* 公共页面使用基础令牌。管理端在 admin.css 中覆盖对应的颜色和形状。 */
:root {
  --sb-bg: #f8f9fa;
  --sb-surface: #ffffff;
  --sb-surface-2: #f1f3f4;
  --sb-surface-3: #e8eaed;
  --sb-border: #dadce0;
  --sb-border-strong: #bdc1c6;
  --sb-text: #202124;
  --sb-text-2: #5f6368;
  --sb-text-3: #80868b;
  --sb-accent: #1a73e8;
  --sb-accent-hover: #1b66c9;
  --sb-accent-pressed: #185abc;
  --sb-accent-soft: rgba(26, 115, 232, 0.1);
  --sb-on-accent: #ffffff;
  --sb-success: #1e8e3e;
  --sb-success-soft: rgba(52, 168, 83, 0.14);
  --sb-warning: #e37400;
  --sb-warning-soft: rgba(251, 188, 4, 0.18);
  --sb-error: #d93025;
  --sb-error-soft: rgba(217, 48, 37, 0.1);
  --sb-radius-s: 8px;
  --sb-radius: 12px;
  --sb-radius-l: 16px;
  --sb-radius-pill: 999px;
  --sb-shadow-1: 0 1px 2px rgba(60, 64, 67, 0.1), 0 1px 3px rgba(60, 64, 67, 0.06);
  color-scheme: light;
}

html.dark {
  --sb-bg: #000000;
  --sb-surface: #16181c;
  --sb-surface-2: #1d1f23;
  --sb-surface-3: #23272b;
  --sb-border: #2f3336;
  --sb-border-strong: #3e4144;
  --sb-text: #e7e9ea;
  --sb-text-2: #9ca0a6;
  --sb-text-3: #71767b;
  --sb-accent: #1d9bf0;
  --sb-accent-hover: #1a8cd8;
  --sb-accent-pressed: #1771b2;
  --sb-accent-soft: rgba(29, 155, 240, 0.13);
  --sb-on-accent: #ffffff;
  --sb-success: #00ba7c;
  --sb-success-soft: rgba(0, 186, 124, 0.13);
  --sb-warning: #ffd400;
  --sb-warning-soft: rgba(255, 212, 0, 0.13);
  --sb-error: #f4212e;
  --sb-error-soft: rgba(244, 33, 46, 0.13);
  --sb-shadow-1: 0 0 0 rgba(0, 0, 0, 0);
  color-scheme: dark;
}

* {
  margin: 0;
  padding: 0;
  box-sizing: border-box;
}

body {
  font-family: -apple-system, BlinkMacSystemFont, Roboto, "Segoe UI", "Helvetica Neue", Arial,
    "Noto Sans", sans-serif;
  color: var(--sb-text);
  background: var(--sb-bg);
  transition: background-color 0.3s;
  text-rendering: optimizeLegibility;
  -webkit-font-smoothing: antialiased;
}

html,
body,
#app {
  min-height: 100%;
}

button,
input,
textarea {
  font: inherit;
}

.startup-status {
  min-height: 100vh;
  display: grid;
  place-content: center;
  justify-items: center;
  gap: 12px;
  padding: 24px;
  text-align: center;
}

.startup-status a {
  color: var(--sb-accent);
}

::selection {
  color: var(--sb-on-accent);
  background: var(--sb-accent);
}

::-webkit-scrollbar {
  width: 10px;
  height: 10px;
}

::-webkit-scrollbar-thumb {
  background: var(--sb-border-strong);
  border: 3px solid transparent;
  border-radius: 999px;
  background-clip: content-box;
}

::-webkit-scrollbar-thumb:hover {
  background-color: var(--sb-text-3);
}

/* 工具类 */
.mt-md { margin-top: 16px; }
.mt-sm { margin-top: 12px; }
.ml-sm { margin-left: 12px; }
.font-icon { font-size: 20px; }
.font-xs { font-size: 12px; }
.w-sm { width: 200px; }
.w-md { width: 300px; }
.cursor-pointer { cursor: pointer; }
</style>
