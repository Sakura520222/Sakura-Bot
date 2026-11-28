<template>
  <n-card size="small" :title="t('pay.title')">
    <template #header-extra
      ><n-button size="small" secondary :loading="busy" @click="refresh">{{
        t("ai.completion.reload")
      }}</n-button></template
    >
    <n-alert v-if="error" type="error" role="alert">{{ error }}</n-alert>
    <n-skeleton v-if="!data && !error" text :repeat="3" />
    <n-tabs v-if="data" type="line">
      <n-tab-pane name="notices" :tab="t('pay.notices')">
        <n-empty
          v-if="!data.notices.length"
          :description="t('pay.no_notice')"
        />
        <n-list v-else>
          <n-list-item v-for="n in data.notices" :key="n.id">
            <n-space vertical :size="3"
              ><n-text :strong="!n.read">{{
                t("pay.notice." + n.kind)
              }}</n-text>
              <template v-if="n.forward_usage">
                <n-text>{{ getChannelName(n.forward_usage.source.id, n.forward_usage.source.username, n.forward_usage.source.title) }}
                  → {{ getChannelName(n.forward_usage.target.id, n.forward_usage.target.username, n.forward_usage.target.title) }}</n-text>
                <n-text depth="3">{{ t('pay.notice.forwarding_usage_detail', {
                  date: n.forward_usage.utc_date,
                  tokens: n.forward_usage.tokens.toLocaleString(),
                  threshold: n.forward_usage.threshold.toLocaleString(),
                }) }}</n-text>
              </template>
              <n-text v-else depth="3"
                >{{ date(n.created_at) }} ·
                {{ formatPaymentMicros(n.amount_micros, n.currency) }} · {{ n.ref }}</n-text
              >
            </n-space>
          </n-list-item>
        </n-list>
        <n-button
          v-if="owner && unread.length"
          secondary
          size="small"
          :loading="busy"
          @click="perform(() => readNotices(unread))"
          >{{ t("pay.read") }}</n-button
        >
      </n-tab-pane>
      <n-tab-pane name="autopay" :tab="t('pay.auto')">
        <n-space vertical>
          <n-text
            >{{ t("pay.state") }} · {{ stateText(data.auto.state) }}</n-text
          >
          <n-text v-if="data.auto.id" depth="3">{{
            t("pay.summary", {
              a: usd(data.auto.amount_cents),
              t: usd(data.auto.threshold_cents),
              c: usd(data.auto.monthly_cap_cents),
            })
          }}</n-text>
          <n-button
            v-if="
              owner &&
              data.auto.id &&
              !['revoked', 'expired', 'off'].includes(data.auto.state)
            "
            size="small"
            secondary
            :loading="busy"
            @click="perform(disableAuto)"
            >{{ t("pay.revoke") }}</n-button
          >
          <n-alert v-if="!data.stripe" type="info">{{
            t("pay.stripe_off")
          }}</n-alert>
          <n-form
            v-else-if="owner"
            label-placement="top"
            :disabled="busy"
            @submit.prevent="setup"
          >
            <div class="fields">
              <n-form-item :label="t('pay.threshold')"
                ><n-input-number
                  v-model:value="threshold"
                  :min="0.01"
                  :max="10000"
                  :precision="2"
              /></n-form-item>
              <n-form-item :label="t('pay.amount')"
                ><n-input-number
                  v-model:value="amount"
                  :min="1"
                  :max="10000"
                  :precision="2"
              /></n-form-item>
              <n-form-item :label="t('pay.cap')"
                ><n-input-number
                  v-model:value="cap"
                  :min="1"
                  :max="10000"
                  :precision="2"
              /></n-form-item>
            </div>
            <n-space vertical>
              <n-checkbox v-model:checked="agree">{{
                t("pay.auto_consent", {
                  a: usd(cents(amount)),
                  t: usd(cents(threshold)),
                  c: usd(cents(cap)),
                })
              }}</n-checkbox>
              <n-text depth="3">{{ t("pay.cancel_terms") }}</n-text>
              <n-button
                attr-type="submit"
                type="primary"
                :loading="busy"
                :disabled="!canSetup"
                >{{ t("pay.authorize") }}</n-button
              >
            </n-space>
          </n-form>
        </n-space>
      </n-tab-pane>
      <n-tab-pane name="renew" :tab="t('pay.renew')">
        <n-space vertical>
          <n-text
            >{{ t("pay.state") }} · {{ stateText(data.renewal.state) }}</n-text
          >
          <n-text v-if="data.renewal.version" depth="3"
            >{{ data.renewal.plan_code }} ·
            {{
              t("pay.renew_summary", {
                m: data.renewal.months,
                c: usd(data.renewal.cap_cents),
                n: data.renewal.remaining,
              })
            }}</n-text
          >
          <n-button
            v-if="owner && ['active', 'paused'].includes(data.renewal.state)"
            secondary
            size="small"
            :loading="busy"
            @click="disableRenew"
            >{{ t("pay.disable_renew") }}</n-button
          >
          <n-empty v-if="!term" :description="t('pay.no_term')" />
          <n-form
            v-else-if="owner"
            label-placement="top"
            :disabled="busy"
            @submit.prevent="renew"
          >
            <div class="fields">
              <n-form-item :label="t('pay.period')"
                ><n-select
                  v-model:value="months"
                  :options="[
                    { label: t('billing.term.month'), value: 1 },
                    { label: t('billing.term.year'), value: 12 },
                  ]"
              /></n-form-item>
              <n-form-item :label="t('pay.renew_cap')"
                ><n-input-number
                  v-model:value="renewCap"
                  :min="1"
                  :max="10000"
                  :precision="2"
              /></n-form-item>
              <n-form-item :label="t('pay.cycles')"
                ><n-input-number
                  v-model:value="cycles"
                  :min="1"
                  :max="12"
                  :precision="0"
              /></n-form-item>
            </div>
            <n-space vertical>
              <n-checkbox v-model:checked="renewAgree">{{
                t("pay.renew_consent", {
                  p: term.plan_code,
                  m: months,
                  c: usd(cents(renewCap)),
                  n: cycles || 0,
                  total: usd(cents(renewCap) * (cycles || 0)),
                })
              }}</n-checkbox>
              <n-text depth="3">{{
                t("pay.due", { at: date(term.ends_at), price: usd(quote) })
              }}</n-text>
              <n-button
                attr-type="submit"
                type="primary"
                :disabled="
                  !renewAgree || !quote || cents(renewCap) < quote || !cycles
                "
                :loading="busy"
                >{{ t("pay.enable_renew") }}</n-button
              >
            </n-space>
          </n-form>
        </n-space>
      </n-tab-pane>
      <n-tab-pane name="orders" :tab="t('pay.orders')">
        <n-empty v-if="!data.orders.length" :description="t('pay.no_orders')" />
        <n-list v-else
          ><n-list-item v-for="order in data.orders" :key="order.id">
            <n-space vertical :size="3"
              ><strong
                >{{ order.provider }} ·
                {{ formatPaymentMicros(order.amount_micros, order.currency) }} ·
                {{ stateText(order.state) }}</strong
              >
              <n-text depth="3"
                >{{ order.created_at }} UTC · {{ order.id }}</n-text
              >
              <n-text v-if="order.loss_micros || order.term_state"
                >{{ t("pay.loss", { a: formatPaymentMicros(order.loss_micros, order.currency) }) }}
                {{
                  order.term_state ? stateText(order.term_state) : ""
                }}</n-text
              >
              <n-space v-if="owner && order.state === 'review'">
                <n-button
                  secondary
                  size="small"
                  @click="perform(() => inspectAuto(order.id, 'inspect'))"
                  >{{ t("pay.inspect") }}</n-button
                >
                <n-button
                  secondary
                  size="small"
                  @click="perform(() => inspectAuto(order.id, 'cancel'))"
                  >{{ t("pay.cancel_unconfirmed") }}</n-button
                >
              </n-space>
            </n-space></n-list-item
          ></n-list
        >
      </n-tab-pane>
      <n-tab-pane name="export" :tab="t('pay.export')">
        <n-form
          label-placement="top"
          :disabled="busy"
          @submit.prevent="download"
        >
          <div class="fields">
            <n-form-item :label="t('pay.report')"
              ><n-select
                v-model:value="kind"
                :options="
                  ['ledger', 'usage', 'payments', 'adjustments'].map(
                    (value) => ({ value, label: t('pay.report_' + value) }),
                  )
                "
            /></n-form-item>
            <n-form-item :label="t('pay.from')"
              ><n-input v-model:value="from" placeholder="YYYY-MM-DD"
            /></n-form-item>
            <n-form-item :label="t('pay.to')"
              ><n-input v-model:value="to" placeholder="YYYY-MM-DD"
            /></n-form-item>
          </div>
          <n-button
            attr-type="submit"
            :disabled="!from || !to || from > to"
            :loading="busy"
            >{{ t("pay.download") }}</n-button
          >
        </n-form>
      </n-tab-pane>
    </n-tabs>
  </n-card>
</template>
<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from "vue";
import { useI18n } from "@/i18n";
import { getChannelName } from "@/utils/formatters";
import {
  formatPaymentMicros,
  type PlanInfo,
  type PurchasedTerm,
} from "@/api/billing";
import {
  getPayments,
  authorizeAuto,
  disableAuto,
  setWalletRenewal,
  readNotices,
  inspectAuto,
  exportBill,
  type Payments,
} from "@/api/payments";
import { saveError } from "@/composables/autosave";
const props = defineProps<{
    owner: boolean;
    plans: PlanInfo[];
    terms: PurchasedTerm[];
  }>(),
  { t } = useI18n();
const data = ref<Payments | null>(null),
  busy = ref(false),
  error = ref(""),
  agree = ref(false),
  renewAgree = ref(false);
const threshold = ref<number | null>(2),
  amount = ref<number | null>(10),
  cap = ref<number | null>(20),
  months = ref(1),
  cycles = ref<number | null>(1),
  renewCap = ref<number | null>(null);
const today = new Date().toISOString().slice(0, 10),
  from = ref(today.slice(0, 8) + "01"),
  to = ref(today),
  kind = ref("ledger");
const unread = computed(
  () => data.value?.notices.filter((n) => !n.read).map((n) => n.id) || [],
);
const term = computed(
  () =>
    [...props.terms]
      .filter((v) => v.ends_at > Date.now() / 1000)
      .sort((a, b) => b.ends_at - a.ends_at)[0],
);
const quote = computed(() =>
  Math.round(
    ((props.plans.find((p) => p.code === term.value?.plan_code)
      ?.monthly_price_micros || 0) *
      months.value) /
      10000,
  ),
);
const cents = (v: number | null) => Math.round((v || 0) * 100),
  usd = (v: number) => "$" + (v / 100).toFixed(2);
const date = (s: number) => new Date(s * 1000).toLocaleString(),
  stateText = (s: string) => t("pay.state." + s);
const canSetup = computed(
  () =>
    agree.value &&
    cents(threshold.value) > 0 &&
    cents(amount.value) >= 100 &&
    cents(cap.value) >= cents(amount.value),
);
const controller = new AbortController();
let fingerprint = "",
  key = "";
watch([amount, threshold, cap], () => {
  agree.value = false;
});
watch([months, cycles, renewCap], () => {
  renewAgree.value = false;
});
watch(
  quote,
  (v) => {
    if (v > 0) renewCap.value = v / 100;
  },
  { immediate: true },
);
function report(e: unknown) {
  error.value =
    (e as { response?: { data?: { message?: string } } })?.response?.data
      ?.message || saveError(e);
}
async function refresh() {
  try {
    data.value = await getPayments(controller.signal);
    error.value = "";
  } catch (e) {
    if (!controller.signal.aborted) report(e);
  }
}
async function perform(action: () => Promise<unknown>) {
  if (busy.value) return;
  busy.value = true;
  error.value = "";
  try {
    await action();
    if (!controller.signal.aborted) await refresh();
  } catch (e) {
    if (!controller.signal.aborted) report(e);
  } finally {
    busy.value = false;
  }
}
function setup() {
  if (!canSetup.value) return;
  const terms = {
    threshold_cents: cents(threshold.value),
    amount_cents: cents(amount.value),
    monthly_cap_cents: cents(cap.value),
    agree: true,
  };
  const snapshot = JSON.stringify(terms);
  if (snapshot !== fingerprint) {
    fingerprint = snapshot;
    key = Array.from(crypto.getRandomValues(new Uint8Array(16)), (v) =>
      v.toString(16).padStart(2, "0"),
    ).join("");
  }
  void perform(async () => {
    const url = await authorizeAuto(terms, key);
    if (!controller.signal.aborted) window.location.assign(url);
  });
}
function renew() {
  if (!data.value || !term.value || !renewAgree.value) return;
  const version = data.value.renewal.version,
    plan = term.value.plan_code;
  void perform(async () => {
    await setWalletRenewal({
      version,
      enabled: true,
      plan_code: plan,
      months: months.value,
      cap_cents: cents(renewCap.value),
      cycles: cycles.value || 0,
      agree: true,
    });
    renewAgree.value = false;
  });
}
function disableRenew() {
  if (!data.value) return;
  const version = data.value.renewal.version;
  void perform(() => setWalletRenewal({ version, enabled: false }));
}
function download() {
  void perform(() => exportBill(kind.value, from.value, to.value));
}
onMounted(refresh);
onUnmounted(() => controller.abort());
</script>
<style scoped>
.fields {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 185px), 1fr));
  gap: 0 16px;
}
.n-input-number {
  width: 100%;
}
</style>
