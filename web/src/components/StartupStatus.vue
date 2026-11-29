<template>
  <main class="startup-status" :role="failed ? 'alert' : 'status'">
    <p>{{ failed ? labels.failed : labels.loading }}</p>
    <a href="">{{ labels.reload }}</a>
  </main>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { useI18n } from "../i18n";

defineProps<{ failed?: boolean }>();
const { locale } = useI18n();
const messages = {
  "zh-CN": { loading: "正在加载 Sakura-Bot…", failed: "页面加载失败。", reload: "重新加载" },
  "zh-TW": { loading: "正在載入 Sakura-Bot…", failed: "頁面載入失敗。", reload: "重新載入" },
  "en-US": { loading: "Loading Sakura-Bot…", failed: "The page couldn't load.", reload: "Reload" },
  "ja-JP": { loading: "Sakura-Bot を読み込み中…", failed: "ページを読み込めませんでした。", reload: "再読み込み" },
};
const labels = computed(() => messages[locale.value] ?? messages["zh-CN"]);
</script>
