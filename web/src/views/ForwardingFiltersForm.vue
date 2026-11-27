<template>
  <n-collapse class="mb-md">
    <n-collapse-item name="filters" :title="t('dist.filter.settings')">
      <n-form-item>
        <n-checkbox :checked="!!filters.forward_original_only" @update:checked="setOriginalOnly">
          {{ t("dist.filter.original") }}
        </n-checkbox>
      </n-form-item>
      <n-form-item v-for="field in listFields" :key="field" :label="t('dist.filter.' + field)">
        <n-input
          :value="lines[field]"
          type="textarea"
          :autosize="{ minRows: 2, maxRows: 5 }"
          :placeholder="t('dist.filter.one_per_line')"
          @update:value="(text: string) => setLines(field, text)"
        />
      </n-form-item>
      <n-form-item :label="t('dist.filter.media_kinds')">
        <n-select
          :value="filters.media_kinds ?? []"
          :options="attachmentOptions"
          multiple
          clearable
          @update:value="setMediaKinds"
        />
      </n-form-item>
      <n-form-item :label="t('dist.filter.media_limit')">
        <n-input-number v-model:value="maxMediaMiB" :min="0.01" :precision="2" clearable />
      </n-form-item>
      <n-divider />
      <n-form-item :label="t('dist.filter.sample_text')">
        <n-input v-model:value="sampleText" type="textarea" :autosize="{ minRows: 2, maxRows: 5 }" maxlength="4096" />
      </n-form-item>
      <n-form-item :label="t('dist.filter.sample_kind')">
        <n-select v-model:value="sampleKind" :options="sampleOptions" />
      </n-form-item>
      <n-form-item v-if="sampleKind !== 'text' && sampleKind !== 'poll'" :label="t('dist.filter.sample_size')">
        <n-input-number v-model:value="sampleSize" :min="1" :precision="0" clearable />
      </n-form-item>
      <n-form-item v-if="expectsOutput" :label="t('dist.filter.sample_output')">
        <n-input v-model:value="sampleOutput" type="textarea" :autosize="{ minRows: 2, maxRows: 5 }" maxlength="4096" />
      </n-form-item>
      <n-space align="center" justify="space-between">
        <n-checkbox v-model:checked="sampleForwarded">{{ t("dist.filter.sample_forwarded") }}</n-checkbox>
        <n-button secondary :loading="previewing" :disabled="sampleKind === 'text' && !sampleText.trim()" @click="preview">
          {{ t("dist.filter.preview") }}
        </n-button>
      </n-space>
      <n-alert v-if="previewError" class="mt-md" type="error">{{ t(previewError) }}</n-alert>
      <n-alert v-else-if="result" class="mt-md" :type="previewTone">
        {{ result.reason ? t("dist.reason." + result.reason) : t("dist.filter." + result.result) }}
      </n-alert>
    </n-collapse-item>
  </n-collapse>
</template>

<script setup lang="ts">
import { computed, reactive, ref, watch } from "vue";
import { isAxiosError } from "axios";
import { previewDistributionFilters, type DistributionFilters, type FilterPreview } from "@/api/distribution";
import { useI18n } from "@/i18n";

const filters = defineModel<DistributionFilters>({ required: true });
const props = defineProps<{ community: string; mode: string }>();
const { t } = useI18n();
const listFields = ["keywords", "blacklist", "patterns", "blacklist_patterns", "output_blacklist_patterns"] as const;
type ListField = typeof listFields[number];
const lines = reactive({
  keywords: filters.value.keywords?.join("\n") ?? "",
  blacklist: filters.value.blacklist?.join("\n") ?? "",
  patterns: filters.value.patterns?.join("\n") ?? "",
  blacklist_patterns: filters.value.blacklist_patterns?.join("\n") ?? "",
  output_blacklist_patterns: filters.value.output_blacklist_patterns?.join("\n") ?? "",
});
const attachmentKinds = ["photo", "video", "document", "audio", "animation", "voice", "sticker", "video_note"];
const options = (kinds: string[]) => kinds.map(value => ({ value, label: t("dist.filter.kind_" + value) }));
const attachmentOptions = computed(() => options(attachmentKinds));
const sampleOptions = computed(() => options(["text", ...attachmentKinds, "poll"]));
const bytesPerMiB = 1 << 20;
const maxMediaMiB = computed({
  get: () => filters.value.max_media_bytes ? filters.value.max_media_bytes / bytesPerMiB : null,
  set: value => {
    filters.value = { ...filters.value, max_media_bytes: value == null ? undefined : Math.round(value * bytesPerMiB) };
  },
});

const sampleText = ref("");
const sampleKind = ref("text");
const sampleSize = ref<number | null>(null);
const sampleForwarded = ref(false);
const sampleOutput = ref("");
const expectsOutput = computed(() => props.mode === "smart" && !!filters.value.output_blacklist_patterns?.length);
const result = ref<FilterPreview | null>(null);
const previewTone = computed(() => result.value?.result === "allowed" ? "success" : result.value?.result === "blocked" ? "warning" : "info");
const previewError = ref("");
const previewing = ref(false);
let sampleRevision = 0;

function setLines(field: ListField, value: string) {
  lines[field] = value;
  const entries = value.split(/\r?\n/).filter(line => line.trim());
  filters.value = { ...filters.value, [field]: entries };
}

function setOriginalOnly(value: boolean) {
  filters.value = { ...filters.value, forward_original_only: value };
}

function setMediaKinds(value: string[]) {
  filters.value = { ...filters.value, media_kinds: value };
}

watch([filters, sampleText, sampleKind, sampleSize, sampleForwarded, sampleOutput, () => props.mode], () => {
  sampleRevision++;
  result.value = null;
  previewError.value = "";
}, { flush: "sync", deep: true });

async function preview() {
  if (previewing.value) return;
  const revision = sampleRevision;
  previewing.value = true;
  previewError.value = "";
  try {
    const output = await previewDistributionFilters(props.community, props.mode, filters.value, [{
      text: sampleText.value,
      kind: sampleKind.value,
      size_bytes: sampleKind.value === "text" || sampleKind.value === "poll" ? undefined : sampleSize.value ?? undefined,
      forwarded: sampleForwarded.value,
      output_text: expectsOutput.value && sampleOutput.value.trim() ? sampleOutput.value : undefined,
    }]);
    if (revision === sampleRevision) result.value = output;
  } catch (e) {
    if (revision === sampleRevision) {
      previewError.value = isAxiosError(e) && e.response?.data?.code === "INVALID_DISTRIBUTION_FILTERS"
        ? "dist.filter.invalid" : "mguard.error";
    }
  } finally {
    previewing.value = false;
  }
}
</script>
