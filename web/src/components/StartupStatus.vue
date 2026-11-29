<template>
  <main class="sakura-admin login-container startup-status">
    <section class="entry-card startup-card">
      <div class="login-brand"><span class="login-logo" aria-hidden="true">🌸</span><span>Sakura-Bot</span></div>
      <div class="startup-feedback" :class="{ 'startup-error': failed }" :role="failed ? 'alert' : 'status'">
        <span v-if="!failed" class="startup-spinner" aria-hidden="true"></span>
        <p>{{ failed ? labels.failed : labels.loading }}</p>
      </div>
      <a class="startup-reload" href="">{{ labels.reload }}</a>
    </section>
  </main>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { useI18n } from "../i18n";

defineProps<{ failed?: boolean }>();
const { locale } = useI18n();
const messages = {
  "zh-CN": { loading: "正在加载…", failed: "页面加载失败。", reload: "重新加载" },
  "zh-TW": { loading: "正在載入…", failed: "頁面載入失敗。", reload: "重新載入" },
  "en-US": { loading: "Loading…", failed: "The page couldn't load.", reload: "Reload" },
  "ja-JP": { loading: "読み込み中…", failed: "ページを読み込めませんでした。", reload: "再読み込み" },
};
const labels = computed(() => messages[locale.value] ?? messages["zh-CN"]);
</script>
