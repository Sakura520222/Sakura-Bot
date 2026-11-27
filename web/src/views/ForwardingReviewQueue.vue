<template>
  <n-modal :show="true" preset="card" class="modal-responsive" :title="t('dist.review.queue')"
    :closable="!deciding" :mask-closable="!deciding" :close-on-esc="!deciding" @update:show="close">
    <n-space vertical size="medium">
      <n-space justify="end">
        <n-button secondary size="small" :loading="loading" :disabled="!!deciding" @click="load()">
          {{ t("mguard.reload") }}
        </n-button>
      </n-space>
      <n-alert v-if="error" type="error" role="alert">{{ t(error) }}</n-alert>
      <n-empty v-if="!loading && !error && !items.length" :description="t('dist.review.empty')" />
      <n-list v-if="items.length" class="review-list" :aria-label="t('dist.review.queue')">
        <n-list-item v-for="review in items" :key="review.id">
          <n-space vertical size="small">
            <n-space align="center">
              <strong>{{ routeLabel(review) }}</strong>
              <n-tag size="small">{{ t("dist." + review.mode) }}</n-tag>
              <n-text depth="2">{{ new Date(review.created_at_ms).toLocaleString() }}</n-text>
            </n-space>
            <section v-for="post in review.items" :key="post.source_message_id" class="review-post">
              <n-space align="center" size="small">
                <n-text depth="2">#{{ post.source_message_id }}{{ post.target_message_id ? ` → #${post.target_message_id}` : "" }}</n-text>
                <n-text depth="2">{{ t("dist.filter.kind_" + post.kind) }}</n-text>
                <n-button v-if="post.source_link" tag="a" text type="primary" :href="post.source_link" target="_blank" rel="noopener noreferrer">
                  {{ t("dist.review.source") }}
                </n-button>
              </n-space>
              <p v-if="post.text" class="review-text">{{ post.text }}</p>
            </section>
            <n-space justify="end">
              <n-popconfirm @positive-click="decide(review, 'reject')">
                <template #trigger>
                  <n-button size="small" tertiary type="error" :disabled="loading || !!deciding">{{ t("dist.review.reject") }}</n-button>
                </template>
                {{ t("dist.review.reject_hint") }}
              </n-popconfirm>
              <n-button type="primary" size="small" :loading="deciding === review.id" :disabled="loading || !!deciding"
                @click="decide(review, 'approve')">{{ t("dist.review.approve") }}</n-button>
            </n-space>
          </n-space>
        </n-list-item>
      </n-list>
      <n-button v-if="nextCursor" secondary :loading="loading" :disabled="!!deciding" @click="load(true)">
        {{ t("dist.review.more") }}
      </n-button>
    </n-space>
  </n-modal>
</template>

<script setup lang="ts">
import { onMounted, onScopeDispose, ref } from "vue";
import { isAxiosError } from "axios";
import { useMessage } from "naive-ui";
import { decideDeliveryReview, listDeliveryReviews, type DeliveryReview } from "@/api/distribution";
import { useI18n } from "@/i18n";

const props = defineProps<{ community: string; routeLabel: (review: DeliveryReview) => string }>();
const emit = defineEmits<{ close: [] }>();
const { t } = useI18n();
const messages = useMessage();
const items = ref<DeliveryReview[]>([]);
const nextCursor = ref<string>();
const loading = ref(false);
const deciding = ref("");
const error = ref("");
const controller = new AbortController();
onScopeDispose(() => controller.abort());

function close(show: boolean) {
  if (!show && !deciding.value) emit("close");
}

async function load(append = false) {
  if (loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    const page = await listDeliveryReviews(props.community, append ? nextCursor.value : undefined, controller.signal);
    items.value = append ? [...items.value, ...page.items] : page.items;
    nextCursor.value = page.next_cursor;
  } catch (cause) {
    if (controller.signal.aborted) return;
    const forbidden = isAxiosError(cause) && cause.response?.status === 403;
    if (forbidden) {
      items.value = [];
      nextCursor.value = undefined;
    }
    error.value = forbidden ? "dist.permission" : "mguard.error";
  } finally {
    loading.value = false;
  }
}

async function decide(review: DeliveryReview, decision: "approve" | "reject") {
  if (deciding.value || loading.value) return;
  deciding.value = review.id;
  error.value = "";
  try {
    await decideDeliveryReview(props.community, review.id, decision, controller.signal);
    if (controller.signal.aborted) return;
    items.value = items.value.filter((item) => item.id !== review.id);
    messages.success(t(decision === "approve" ? "dist.review.approved" : "dist.review.rejected"));
    await load();
  } catch (cause) {
    if (controller.signal.aborted) return;
    const status = isAxiosError(cause) ? cause.response?.status : undefined;
    if (status === 409 || status === 404) {
      await load();
      error.value = "dist.review.changed";
    } else {
      error.value = status === 403 ? "dist.permission" : "mguard.error";
    }
  } finally {
    deciding.value = "";
  }
}

onMounted(() => void load());
</script>

<style scoped>
.review-list { max-height: 55vh; overflow: auto; }
strong, .review-text { overflow-wrap: anywhere; }
.review-post { border-top: 1px solid var(--sb-border); padding-top: 8px; }
.review-text { margin: 8px 0; white-space: pre-wrap; }
</style>
