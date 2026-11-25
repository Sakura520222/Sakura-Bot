<template>
  <n-space vertical>
    <n-space v-for="(step, i) in steps" :key="i" align="center" wrap>
      <n-select
        :value="step.kind"
        :options="kinds"
        :aria-label="t('flows.action')"
        style="width: 140px"
        @update:value="(kind: ActionKind) => change(i, kind)"
      />
      <n-input-number
        v-if="step.kind === 'wait'"
        :value="step.seconds ?? 1"
        :min="1"
        :max="2592000"
        :precision="0"
        :aria-label="t('flows.seconds')"
        @update:value="
          (n: number | null) => patch(i, { kind: 'wait', seconds: n ?? 1 })
        "
      >
        <template #suffix>{{ t("flows.seconds") }}</template>
      </n-input-number>
      <n-input
        v-else
        :value="step.text ?? ''"
        :maxlength="step.kind === 'tag' ? 64 : 500"
        :placeholder="t('flows.' + step.kind)"
        @update:value="(text: string) => patch(i, { kind: step.kind, text })"
      />
      <n-button size="small" :disabled="i === 0" @click="up(i)">{{
        t("flows.up")
      }}</n-button>
      <n-button size="small" @click="remove(i)">{{
        t("flows.remove")
      }}</n-button>
    </n-space>
    <n-button
      size="small"
      :disabled="steps.length >= 16"
      @click="emit('update:steps', [...steps, { kind: 'notice', text: '' }])"
    >
      {{ t("flows.add_step") }}
    </n-button>
  </n-space>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { ActionKind, FlowStep } from "@/api/workflows";
import { useI18n } from "@/i18n";
const props = defineProps<{ steps: FlowStep[] }>();
const emit = defineEmits<{ "update:steps": [steps: FlowStep[]] }>();
const { t } = useI18n();
const kinds = computed(() =>
  (["notice", "tag", "wait", "approval"] as const).map((value) => ({
    label: t("flows." + value),
    value,
  })),
);
function patch(i: number, step: FlowStep) {
  emit(
    "update:steps",
    props.steps.map((old, n) => (n === i ? step : old)),
  );
}
function change(i: number, kind: ActionKind) {
  patch(i, kind === "wait" ? { kind, seconds: 60 } : { kind, text: "" });
}
function remove(i: number) {
  emit(
    "update:steps",
    props.steps.filter((_, n) => n !== i),
  );
}
function up(i: number) {
  if (i === 0) return;
  const reordered = [...props.steps];
  [reordered[i - 1], reordered[i]] = [reordered[i]!, reordered[i - 1]!];
  emit("update:steps", reordered);
}
</script>
