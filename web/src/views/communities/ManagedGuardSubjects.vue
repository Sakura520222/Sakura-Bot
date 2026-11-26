<template>
  <n-space vertical>
    <n-spin v-if="initial" size="small" />
    <n-card
      v-for="kind in available"
      :key="kind"
      size="small"
      role="region"
      :aria-label="label(kind)"
      :title="label(kind)"
    >
      <n-alert v-if="lists[kind].error" type="error" class="list-gap">{{
        t("guardlist.error")
      }}</n-alert>
      <n-form v-if="lists[kind].editable" label-placement="top" @submit.prevent>
        <n-form-item
          :label="t('guardlist.user_id')"
          :validation-status="
            lists[kind].input && !normalized(lists[kind].input)
              ? 'error'
              : undefined
          "
          :feedback="
            lists[kind].input && !normalized(lists[kind].input)
              ? t('guardlist.invalid')
              : undefined
          "
        >
          <n-input
            v-model:value="lists[kind].input"
            :aria-label="label(kind) + ' · ' + t('guardlist.user_id')"
            :input-props="{ inputmode: 'numeric', autocomplete: 'off' }"
            :maxlength="30"
            placeholder="123456789"
          />
        </n-form-item>
        <n-popconfirm
          @positive-click="change(kind, normalized(lists[kind].input), true)"
          ><template #trigger>
            <n-button
              size="small"
              :disabled="lists[kind].busy || !normalized(lists[kind].input)"
              >{{ t("guardlist.add") }}</n-button
            > </template
          >{{
            t("guardlist.confirm_add", {
              user: normalized(lists[kind].input),
              scope: label(kind),
            })
          }}</n-popconfirm
        >
      </n-form>
      <n-empty
        v-if="
          !lists[kind].users.length &&
          !lists[kind].loading &&
          !lists[kind].error
        "
        :description="t('guardlist.empty')"
      />
      <n-list v-else>
        <n-list-item v-for="user in lists[kind].users" :key="user">
          <n-space justify="space-between" align="center"
            ><n-text code>{{ user }}</n-text>
            <n-popconfirm
              v-if="lists[kind].editable"
              @positive-click="change(kind, user, false)"
              ><template #trigger>
                <n-button
                  size="tiny"
                  quaternary
                  :disabled="lists[kind].busy"
                  :aria-label="t('guardlist.remove') + ' ' + user"
                  >{{ t("guardlist.remove") }}</n-button
                > </template
              >{{
                t("guardlist.confirm_remove", { user, scope: label(kind) })
              }}</n-popconfirm
            >
          </n-space>
        </n-list-item>
      </n-list>
      <n-button
        v-if="lists[kind].next"
        size="small"
        :loading="lists[kind].loading"
        :disabled="lists[kind].busy"
        @click="fetchPage(kind, true)"
        >{{ t("guardlist.more") }}</n-button
      >
    </n-card>
    <n-empty
      v-if="!initial && !available.length"
      :description="t('guardlist.no_access')"
    />
  </n-space>
</template>
<script setup lang="ts">
import { computed, onBeforeUnmount, reactive, watch } from "vue";
import { useMessage } from "naive-ui";
import { isAxiosError } from "axios";
import api from "@/api/client";
import { useI18n } from "@/i18n";

type Kind = "block" | "exempt";
interface Page {
  users: string[];
  next?: string;
  can_edit: boolean;
}
function blank() {
  return {
    visible: false,
    settled: false,
    editable: false,
    users: [] as string[],
    next: "",
    input: "",
    loading: false,
    busy: false,
    error: false,
  };
}
const props = defineProps<{ base: string; refreshKey: number }>();
const kinds: Kind[] = ["block", "exempt"];
const lists = reactive({ block: blank(), exempt: blank() });
const available = computed(() => kinds.filter((kind) => lists[kind].visible));
const initial = computed(() => kinds.some((kind) => !lists[kind].settled));
const { t } = useI18n(),
  message = useMessage();
const label = (kind: Kind) => t("guardlist." + kind);
function normalized(raw: string) {
  const id = raw.trim();
  return /^[1-9]\d{0,15}$/.test(id) &&
    (id.length < 16 || id <= "4503599627370496")
    ? id
    : "";
}
const active: Partial<Record<Kind, AbortController>> = {};
let generation = 0,
  disposed = false;
async function fetchPage(kind: Kind, append = false) {
  const list = lists[kind];
  active[kind]?.abort();
  const token = new AbortController();
  active[kind] = token;
  list.loading = true;
  list.error = false;
  try {
    const { data } = await api.get<{ data: Page }>(
      props.base + "/subjects/" + kind,
      {
        params: append ? { after: list.next } : undefined,
        signal: token.signal,
      },
    );
    if (token.signal.aborted) return;
    list.users = Array.from(
      new Set([
        ...(append ? list.users : []),
        ...(data.data.users || []).filter(
          (id) => typeof id === "string" && normalized(id),
        ),
      ]),
    );
    list.next = normalized(data.data.next || "");
    list.editable = data.data.can_edit === true;
    list.visible = true;
  } catch (e) {
    if (token.signal.aborted) return;
    list.users = [];
    list.next = "";
    list.editable = false;
    if (
      isAxiosError(e) &&
      (e.response?.status === 403 || e.response?.status === 401)
    ) {
      list.visible = false;
      list.input = "";
    } else {
      list.visible = true;
      list.error = true;
    }
  } finally {
    if (!token.signal.aborted) {
      list.loading = false;
      list.settled = true;
    }
  }
}
async function change(kind: Kind, user: string, enabled: boolean) {
  const list = lists[kind];
  if (!normalized(user) || !list.editable || list.busy) return;
  const seq = generation;
  list.busy = true;
  list.error = false;
  try {
    await api.put(props.base + "/subjects/" + kind + "/" + user, { enabled });
    if (disposed || seq !== generation) return;
    if (enabled) list.input = "";
    message.success(
      t(enabled ? "guardlist.added" : "guardlist.removed", { user }),
    );
    await fetchPage(kind);
  } catch (e) {
    if (disposed || seq !== generation) return;
    if (
      isAxiosError(e) &&
      (e.response?.status === 403 || e.response?.status === 401)
    ) {
      list.users = [];
      list.next = "";
      list.editable = false;
      list.visible = false;
      message.warning(t("guardlist.access_changed"));
      await fetchPage(kind);
    } else {
      list.error = true;
    }
  } finally {
    if (!disposed && seq === generation) list.busy = false;
  }
}
watch(
  () => [props.base, props.refreshKey] as const,
  (next, previous) => {
    if (previous && previous[0] === next[0] && kinds.some((k) => lists[k].busy))
      return;
    generation++;
    for (const kind of kinds) {
      Object.assign(lists[kind], blank());
      void fetchPage(kind);
    }
  },
  { immediate: true },
);
onBeforeUnmount(() => {
  disposed = true;
  for (const kind of kinds) active[kind]?.abort();
});
</script>
<style scoped>
.list-gap {
  margin-bottom: 12px;
}
.n-list {
  max-height: 32vh;
  overflow: auto;
}
.n-form {
  margin-bottom: 12px;
}
</style>
