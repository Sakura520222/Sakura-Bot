<template>
  <n-space vertical
    ><n-alert v-if="error" type="error">{{ error }}</n-alert>
    <n-card size="small" :title="t('spaces.builds')">
      <p>{{ t("spaces.build_hint") }}</p>
      <n-form @submit.prevent="enqueue">
        <n-form-item :label="t('spaces.page_title')"
          ><n-input v-model:value="title" :maxlength="140"
        /></n-form-item>
        <n-form-item :label="t('spaces.slug')"
          ><n-input v-model:value="slug" :maxlength="64"
        /></n-form-item>
        <n-form-item :label="t('spaces.sources')"
          ><n-select
            v-model:value="asset"
            :options="
              assets.map((a) => ({
                label: getChannelName(a.telegram_chat_id, a.username, a.title),
                value: a.id,
              }))
            "
        /></n-form-item>
        <n-form-item :label="t('spaces.source_limit')"
          ><n-input-number
            v-model:value="limit"
            :min="1"
            :max="32"
            :precision="0"
        /></n-form-item>
        <n-grid cols="1 700:2" :x-gap="16"
          ><n-gi v-for="stage in stages" :key="stage">
            <n-form-item :label="t('spaces.' + stage)"
              ><n-select
                v-model:value="routes[stage].credential"
                :options="choices"
            /></n-form-item>
            <n-input
              v-if="routes[stage].credential"
              v-model:value="routes[stage].model"
              :placeholder="t('spaces.model')"
            />
            <n-text v-else-if="prices[stage]"
              >{{ prices[stage]?.model }} · {{ t("spaces.price") }}
              {{ formatMicrosUSD(prices[stage]!.input_micros_per_1m) }} /
              {{ formatMicrosUSD(prices[stage]!.output_micros_per_1m) }}</n-text
            >
            <n-text v-else>{{ t("spaces.no_price") }}</n-text>
          </n-gi></n-grid
        >
        <n-form-item class="mt-md"
          ><n-checkbox v-model:checked="agree">{{
            t("spaces.consent")
          }}</n-checkbox></n-form-item
        >
        <n-button
          type="primary"
          attr-type="submit"
          :disabled="!valid"
          :loading="busy"
          >{{ t("spaces.enqueue") }}</n-button
        >
      </n-form>
    </n-card>
    <n-card size="small" :title="t('spaces.jobs')"
      ><template #header-extra
        ><n-button size="small" @click="load">{{
          t("flows.refresh")
        }}</n-button></template
      >
      <n-empty v-if="!jobs.length" :description="t('spaces.empty')" /><n-list
        ><n-list-item v-for="j in jobs" :key="j.id">
          {{ j.title }} · {{ t("spaces.job_" + j.state)
          }}<template v-if="j.reason"> · {{ j.reason }}</template>
          <div v-if="j.review_summary">
            <n-text depth="3"
              >{{ t("spaces.review") }} · {{ j.review_summary.model }} ·
              {{ t("spaces.supported") }}
              {{
                j.review_summary.claims.filter((c) => c.status === "supported")
                  .length
              }}
              / {{ j.review_summary.claims.length }}</n-text
            >
          </div></n-list-item
        ></n-list
      >
    </n-card></n-space
  >
</template>
<script setup lang="ts">
import { getChannelName } from "@/utils/formatters";
import {
  computed,
  onBeforeUnmount,
  onMounted,
  reactive,
  ref,
  watch,
} from "vue";
import {
  spaceGet,
  spaceWrite,
  newSpaceKey,
  type Grant,
} from "@/api/wiki-spaces";
import { listManagedChats, type ManagedChat } from "@/api/onboarding";
import {
  formatMicrosUSD,
  listBYOKCredentials,
  type BYOKCredentialItem,
} from "@/api/billing";
import { useI18n } from "@/i18n";
import { saveError } from "@/composables/autosave";
type Price = {
  model: string;
  price_version: string;
  input_micros_per_1m: number;
  output_micros_per_1m: number;
};
type Job = {
  id: string;
  title: string;
  state: string;
  reason?: string;
  review_summary?: { model: string; claims: { status: string }[] };
};
const props = defineProps<{ cid: string; base: string }>(),
  { t } = useI18n(),
  stages = ["generate", "review"] as const;
const title = ref(""),
  slug = ref(""),
  asset = ref(""),
  limit = ref<number | null>(8),
  agree = ref(false),
  busy = ref(false),
  error = ref("");
const assets = ref<ManagedChat[]>([]),
  credentials = ref<BYOKCredentialItem[]>([]),
  jobs = ref<Job[]>([]);
const prices = ref<{ generate?: Price | null; review?: Price | null }>({}),
  routes = reactive({
    generate: { credential: "", model: "" },
    review: { credential: "", model: "" },
  });
const choices = computed(() => [
  { label: t("spaces.platform"), value: "" },
  ...credentials.value
    .filter((c) => c.enabled)
    .map((c) => ({ label: c.name, value: c.id })),
]);
const payload = computed(() => {
  const route = (s: (typeof stages)[number]) =>
    routes[s].credential
      ? { model: routes[s].model.trim(), credential_id: routes[s].credential }
      : {
          model: prices.value[s]?.model || "",
          price_version: prices.value[s]?.price_version || "",
        };
  return {
    slug: slug.value,
    title: title.value.trim(),
    asset_id: asset.value,
    limit: limit.value,
    generate: route("generate"),
    review: route("review"),
  };
});
const valid = computed(
  () =>
    agree.value &&
    asset.value &&
    title.value.trim() &&
    /^[a-z0-9]+(-[a-z0-9]+)*$/.test(slug.value) &&
    limit.value &&
    payload.value.generate.model &&
    payload.value.review.model,
);
let key = "",
  previous = "",
  timer: ReturnType<typeof setInterval> | undefined;
watch(payload, () => {
  agree.value = false;
});
async function load() {
  try {
    jobs.value = (await spaceGet<Job[]>(props.base + "/builds")) || [];
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
  }
}
onMounted(async () => {
  try {
    const [c, g, p, keys] = await Promise.all([
      listManagedChats(props.cid, new AbortController().signal),
      spaceGet<Grant[]>(props.base + "/grants"),
      spaceGet<typeof prices.value>(props.base + "/builds/quotes"),
      listBYOKCredentials(),
    ]);
    assets.value = c.filter((a) =>
      (g || []).some((grant) => grant.enabled && grant.asset_id === a.id),
    );
    prices.value = p;
    credentials.value = keys.items || [];
    await load();
    timer = setInterval(() => {
      if (
        !document.hidden &&
        jobs.value.some((j) =>
          ["queued", "generating", "reviewing", "saving"].includes(j.state),
        )
      )
        void load();
    }, 5000);
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
  }
});
onBeforeUnmount(() => clearInterval(timer));
async function enqueue() {
  if (!valid.value || busy.value) return;
  busy.value = true;
  error.value = "";
  const body = JSON.stringify(payload.value);
  if (!key || body !== previous) {
    previous = body;
    key = newSpaceKey();
  }
  try {
    await spaceWrite("post", props.base + "/builds", payload.value, key);
    key = "";
    agree.value = false;
    await load();
  } catch (e) {
    error.value = saveError(e) || t("spaces.error");
  } finally {
    busy.value = false;
  }
}
</script>
