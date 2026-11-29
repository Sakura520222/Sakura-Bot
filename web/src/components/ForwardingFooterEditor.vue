<template>
  <n-form-item :label="t('dist.footer_template')">
    <n-select :value="picked" :options="templateOptions" clearable :placeholder="t('dist.footer_fill')" @update:value="applyTemplate" />
  </n-form-item>
  <n-form-item :label="t('dist.filter.footer')" path="custom_footer">
    <n-input v-model:value="footer" type="textarea" :autosize="{ minRows: 2, maxRows: 5 }" :maxlength="maxlength" />
  </n-form-item>
  <n-form-item :label="t('dist.footer_insert')">
    <n-space size="small">
      <n-tooltip v-for="[key, value] in placeholders" :key="key">
        <template #trigger>
          <n-button size="small" secondary @click="insertPlaceholder(value)">{{ t('dist.footer_' + key) }}</n-button>
        </template>
        {{ value }}
      </n-tooltip>
    </n-space>
  </n-form-item>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { useI18n } from "@/i18n";

const footer = defineModel<string>({ required: true });
defineProps<{ maxlength?: number }>();
const { t } = useI18n();
const picked = ref<string | null>(null);
const templates = [
  ["default", "[Source]({source_link}) @{target_channel}\n🌸[助推](https://t.me/boost/{target_channel}) | {assistant_bot} | {submission}"],
  ["simple", "📢 来源: {source_title}\n🔗 {source_link}"],
  ["attribution", "Source: {source_title} | {source_link}"],
  ["full", "📌 来源频道: {source_title}\n🎯 目标频道: {target_title}\n🆔 消息 ID: {message_id}\n🔗 原文: {source_link}"],
  ["link_only", "🔗 {source_link}"],
  ["clear", ""],
] as const;
const placeholders = [
  ["source_link", "{source_link}"], ["source_title", "{source_title}"],
  ["target_title", "{target_title}"], ["source_channel", "{source_channel}"],
  ["target_channel", "{target_channel}"], ["message_id", "{message_id}"],
  ["assistant_bot", "{assistant_bot}"], ["submission", "{submission}"],
] as const;
const templateOptions = computed(() => templates.map(([key, value]) => ({
  label: t("dist.footer_" + key), value,
})));

function applyTemplate(value: string | null) {
  picked.value = value;
  if (value !== null) footer.value = value;
}

function insertPlaceholder(value: string) {
  footer.value += (footer.value && !/\s$/.test(footer.value) ? " " : "") + value;
}
</script>
