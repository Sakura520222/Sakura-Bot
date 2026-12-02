<template>
  <div class="page">
    <header class="page-header">
      <div>
        <h2 class="page-title">账单与真实用量</h2>
        <p class="page-subtitle">
          查看当前订阅套餐与权益配额、Credits 钱包与在途敞口、AI 总开关及按真实用量结算的透明账本。
        </p>
      </div>
      <n-button secondary :loading="loading" @click="loadAll">刷新账务状态</n-button>
    </header>

    <template v-if="loading && !overview">
      <n-card class="mt-md"><n-skeleton text :repeat="5" /></n-card>
    </template>

    <n-card v-else-if="loadError" class="mt-md">
      <n-result status="error" title="账务加载失败" :description="loadError">
        <template #footer>
          <n-button type="primary" @click="loadAll">重新加载</n-button>
        </template>
      </n-result>
    </n-card>

    <template v-else-if="overview">
      <!-- 套餐宽限期/只读降级提示 -->
      <n-alert
        v-if="overview.subscription.status === 'grace_period'"
        type="warning"
        class="mt-md"
        title="订阅已进入 7 天宽限期"
      >
        宽限期内核心群管与已有配置不受影响，请尽快续费以避免超额资源降级为只读状态。
      </n-alert>
      <n-alert
        v-else-if="overview.subscription.status === 'downgraded_readonly'"
        type="error"
        class="mt-md"
        title="订阅已过宽限期，超额资源处于只读保护模式"
      >
        您的全部历史数据与配置已完整保留（绝不删库），续费后即可恢复全部高级配额写入能力。
      </n-alert>

      <!-- 核心账务与权益摘要 -->
      <n-grid :cols="4" :x-gap="14" :y-gap="14" responsive="screen" item-responsive class="mt-md">
        <n-gi span="4 m:2 l:1">
          <n-card size="small" title="可用 Credits 余额">
            <div class="metric-value">{{ formatMicrosUSD(overview.account.available_balance_micros) }}</div>
            <div class="metric-sub">可立即承接额度：{{ formatMicrosUSD(overview.spendable_micros) }}</div>
          </n-card>
        </n-gi>
        <n-gi span="4 m:2 l:1">
          <n-card size="small" title="在途并发软预占">
            <div class="metric-value">{{ formatMicrosUSD(overview.account.reserved_exposure_micros) }}</div>
            <div class="metric-sub">信用层级：{{ overview.account.credit_tier }} · 授信 {{ formatMicrosUSD(overview.account.credit_limit_micros) }}</div>
          </n-card>
        </n-gi>
        <n-gi span="4 m:2 l:1">
          <n-card size="small" title="当前订阅套餐">
            <div class="metric-value">{{ overview.subscription.plan.name }}</div>
            <div class="metric-sub">
              社区上限 {{ overview.subscription.plan.entitlements.max_communities }} · 受管 Chat {{ overview.subscription.plan.entitlements.max_managed_chats }}
            </div>
          </n-card>
        </n-gi>
        <n-gi span="4 m:2 l:1">
          <n-card size="small" title="AI 功能总开关">
            <n-space align="center" justify="space-between">
              <n-tag :type="overview.account.ai_enabled ? 'success' : 'default'" round>
                {{ overview.account.ai_enabled ? "已开启（无单次硬截断）" : "默认关闭" }}
              </n-tag>
              <n-switch
                :value="overview.account.ai_enabled"
                :loading="savingSettings"
                @update:value="toggleAIEnabled"
              />
            </n-space>
            <div class="metric-sub mt-xs">全档位支持 BYOK（零平台 Token 收费）</div>
          </n-card>
        </n-gi>
      </n-grid>

      <!-- 消费提醒与自动充值设置 + 平台管理员人工充值入口 -->
      <n-grid :cols="2" :x-gap="14" :y-gap="14" responsive="screen" item-responsive class="mt-md">
        <n-gi span="2 l:1">
          <n-card title="钱包余额提醒" size="small">
            <n-form label-placement="left" :label-width="140">
              <n-form-item label="低余额告警阈值 ($)">
                <n-input-number v-model:value="settingsForm.alertUSD" :min="0" :precision="2" :step="1" style="width: 100%" />
              </n-form-item>
            </n-form>
            <n-space justify="end">
              <n-button type="primary" size="small" :loading="savingSettings" @click="saveAlertSettings">
                保存余额提醒
              </n-button>
            </n-space>
          </n-card>
        </n-gi>

        <n-gi span="2 l:1">
          <n-card :title="t('billing.checkout.title')" size="small">
            <n-space wrap :size="8">
              <n-tag
                v-for="plan in plans"
                :key="plan.code"
                :type="plan.code === overview.subscription.plan_code ? 'primary' : 'default'"
              >
                {{ plan.name }} ({{ formatMicrosUSD(plan.monthly_price_micros) }}/月 · 赠 {{ formatMicrosUSD(plan.monthly_grant_micros) }})
              </n-tag>
            </n-space>

            <template v-if="overview.stripe_checkout || overview.paddle_checkout || overview.stars_prices">
              <n-divider />
              <n-form inline label-placement="top" @submit.prevent="handleCheckout">
                <n-form-item :label="t('billing.term.purchase')">
                  <n-select v-model:value="checkoutProduct" :options="checkoutProducts" style="min-width: 150px" />
                </n-form-item>
                <n-form-item v-if="selectedPlan" :label="t('billing.term.duration')">
                  <n-select v-model:value="termMonths" :options="termOptions" style="min-width: 110px" />
                </n-form-item>
                <n-form-item v-if="selectedPlan" :label="t('billing.term.total')">
                  <n-text>{{ activeCheckoutProvider === "telegram_stars" ? formatPaymentMicros(starsQuote * 1_000_000, "XTR") : formatMicrosUSD(selectedPlan.monthly_price_micros * termMonths) }}</n-text>
                </n-form-item>
                <n-form-item v-else-if="overview.stripe_checkout" :label="t('billing.checkout.amount')">
                  <n-input-number v-model:value="checkoutUSD" :min="1" :max="10000" :precision="2" :step="5" />
                </n-form-item>
                <n-form-item v-if="checkoutProviders.length > 1" :label="t('billing.checkout.provider')">
                  <n-select v-model:value="checkoutProvider" :options="checkoutProviders" style="min-width: 120px" />
                </n-form-item>
                <n-form-item label=" ">
                  <n-button type="primary" attr-type="submit" :loading="checkingOut" :disabled="!activeCheckoutProvider">{{ t("billing.checkout.pay", { provider: checkoutLabels[activeCheckoutProvider ?? "stripe"] }) }}</n-button>
                </n-form-item>
              </n-form>
            </template>

            <n-list v-if="terms.length">
              <n-list-item v-for="term in terms" :key="term.starts_at">
                {{ term.plan_code }} · {{ new Date(term.starts_at * 1000).toLocaleDateString() }} – {{ new Date(term.ends_at * 1000).toLocaleDateString() }}
              </n-list-item>
            </n-list>

            <template v-if="session?.is_platform_owner">
              <n-divider />
              <n-form inline label-placement="top">
                <n-form-item label="单号 / 兑换码">
                  <n-input v-model:value="redeemForm.code" placeholder="例如 TOPUP-2026-01" />
                </n-form-item>
                <n-form-item label="入账金额 ($)">
                  <n-input-number v-model:value="redeemForm.usd" :min="0.01" :precision="2" :step="5" />
                </n-form-item>
                <n-form-item label=" ">
                  <n-button type="primary" :loading="redeeming" @click="handleRedeem">幂等入账</n-button>
                </n-form-item>
              </n-form>
            </template>
          </n-card>
        </n-gi>
      </n-grid>

      <!-- 真实 Token 用量明细与追加式不可篡改账本 -->
      <RecurringPaymentsPanel :owner="!!session?.roles?.includes('tenant_owner')" :plans="plans" :terms="terms" class="mt-md" />
      <n-card class="mt-md" size="small">
        <n-tabs type="line" animated>
          <n-tab-pane name="usage" tab="AI 真实用量明细">
            <n-empty v-if="usageRecords.length === 0" description="暂无 AI 推理用量记录" />
            <n-data-table v-else :columns="usageColumns" :data="usageRecords" :bordered="false" size="small" />
          </n-tab-pane>
          <n-tab-pane name="ledger" tab="追加式不可篡改账本">
            <n-empty v-if="ledgerEntries.length === 0" description="暂无账本变动流水" />
            <n-data-table v-else :columns="ledgerColumns" :data="ledgerEntries" :bordered="false" size="small" />
          </n-tab-pane>
          <n-tab-pane v-if="session?.roles?.some(role => ['tenant_owner', 'tenant_admin'].includes(role))"
            name="completion" :tab="t('ai.completion.title')" display-directive="show:lazy">
            <TenantCompletionPanel :enabled="overview.account.ai_enabled" @settled="loadAll" />
          </n-tab-pane>
        </n-tabs>
      </n-card>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, h, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { NTag, useMessage, type DataTableColumns } from "naive-ui";
import { useAuthSession } from "@/api/auth";
import { useI18n } from "@/i18n";
import TenantCompletionPanel from "./TenantCompletionPanel.vue";
import RecurringPaymentsPanel from "./RecurringPaymentsPanel.vue";
import {
  formatMicrosUSD,
  formatPaymentMicros,
  getBillingLedger,
  getBillingOverview,
  getBillingUsage,
  getPlans,
  redeemCredits,
  startBillingCheckout,
  getPurchasedTerms,
  type PurchasedTerm,
  updateBillingSettings,
  type BillingOverview,
  type CheckoutProvider,
  type LedgerEntryItem,
  type PlanInfo,
  type UsageRecordItem,
} from "@/api/billing";
import { saveError } from "@/composables/autosave";

const message = useMessage();
const { session } = useAuthSession();
const { t } = useI18n();

const loading = ref(true);
const loadError = ref("");
const savingSettings = ref(false);
const redeeming = ref(false);
const checkingOut = ref(false);
const checkoutUSD = ref<number | null>(5);
const checkoutProduct = ref("");
const checkoutProvider = ref<CheckoutProvider>("stripe");
const termMonths = ref(1);
const terms = ref<PurchasedTerm[]>([]);
const selectedPlan = computed(() => plans.value.find(plan => plan.code === checkoutProduct.value));
const checkoutLabels: Record<CheckoutProvider, string> = { stripe: "Stripe", paddle: "Paddle", telegram_stars: "Telegram Stars" };
const usdCheckout = computed(() => overview.value?.stripe_checkout || overview.value?.paddle_checkout);
const starsQuote = computed(() => overview.value?.stars_prices?.[checkoutProduct.value]?.[String(termMonths.value)] ?? 0);
const checkoutProducts = computed(() => [
  ...(overview.value?.stripe_checkout ? [{ label: t("billing.term.wallet"), value: "" }] : []),
  ...plans.value.filter(plan => plan.active && plan.monthly_price_micros > 0 && (usdCheckout.value || overview.value?.stars_prices?.[plan.code]))
    .map(plan => ({ label: plan.name, value: plan.code })),
]);
const checkoutProviders = computed(() => {
  const choices: { label: string; value: CheckoutProvider }[] = [];
  if (overview.value?.stripe_checkout) choices.push({ label: checkoutLabels.stripe, value: "stripe" });
  if (overview.value?.paddle_checkout && selectedPlan.value) choices.push({ label: checkoutLabels.paddle, value: "paddle" });
  if (selectedPlan.value && starsQuote.value > 0) choices.push({ label: checkoutLabels.telegram_stars, value: "telegram_stars" });
  return choices;
});
const activeCheckoutProvider = computed(() => checkoutProviders.value.find(option => option.value === checkoutProvider.value)?.value ?? checkoutProviders.value[0]?.value);
const termOptions = computed(() => [
  { label: t("billing.term.month"), value: 1 },
  { label: t("billing.term.year"), value: 12 },
].filter(term => usdCheckout.value || overview.value?.stars_prices?.[checkoutProduct.value]?.[String(term.value)]));
let checkoutAttempt: { cents: number; selection: string; key: string } | undefined;
const stripeAttempts = new Map<string, string>();
let stripeStorageAvailable = true;
let stripeScopeVersion = 0;
const stripeScope = computed(() => {
  const account = session.value;
  return account?.authenticated && account.tenant_id && account.user_id
    ? JSON.stringify([account.tenant_id, account.user_id]) : "";
});
watch([stripeScope, () => session.value?.authenticated], () => {
  stripeScopeVersion++;
}, { flush: "sync" });
onBeforeUnmount(() => { stripeScopeVersion++; });

const overview = ref<BillingOverview | null>(null);
const plans = ref<PlanInfo[]>([]);
watch(checkoutProducts, choices => {
  if (!choices.some(choice => choice.value === checkoutProduct.value)) checkoutProduct.value = choices[0]?.value ?? "";
});
watch(termOptions, choices => {
  if (choices.length && !choices.some(choice => choice.value === termMonths.value)) termMonths.value = choices[0].value;
});
const usageRecords = ref<UsageRecordItem[]>([]);
const ledgerEntries = ref<LedgerEntryItem[]>([]);

const settingsForm = reactive({
  alertUSD: 1,
});

const redeemForm = reactive({
  code: "",
  usd: 5,
});

const usageColumns: DataTableColumns<UsageRecordItem> = [
  { title: "功能", key: "feature_code", render: row => row.feature_code === "channel_summary" ? t("channelAi.summary") :
    row.feature_code === "channel_question" ? t("channelAi.question") : row.feature_code === "smart_forward" ? t("dist.smart")+" · "+row.distribution_rule_id : row.feature_code },
  { title: () => t("channelAi.asset"), key: "managed_chat_id", ellipsis: {tooltip:true}, render: row => row.managed_chat_id || "—" },
  { title: "模型", key: "model" },
  {
    title: "模式",
    key: "billing_mode",
    render: (row) =>
      h(NTag, { size: "small", type: row.billing_mode === "byok" ? "success" : "info", bordered: false }, () =>
        row.billing_mode.toUpperCase(),
      ),
  },
  {
    title: "来源",
    key: "usage_source",
    render: (row) =>
      h(NTag, { size: "small", type: row.usage_source === "estimated_fallback" ? "warning" : "default", bordered: false }, () =>
        row.usage_source === "estimated_fallback" ? "断流估算" : "供应商回报",
      ),
  },
  { title: "输入 / 缓存", key: "input_tokens", render: (row) => `${row.input_tokens} / ${row.cache_read_tokens}` },
  { title: "输出 / 思考", key: "output_tokens", render: (row) => `${row.output_tokens} / ${row.reasoning_tokens}` },
  { title: "费用", key: "total_cost_micros", render: (row) => formatMicrosUSD(row.total_cost_micros) },
];

const ledgerColumns: DataTableColumns<LedgerEntryItem> = [
  { title: "类型", key: "entry_type" },
  { title: "变动金额", key: "amount_micros", render: (row) => formatMicrosUSD(row.amount_micros) },
  { title: "结余余额", key: "balance_after_micros", render: (row) => formatMicrosUSD(row.balance_after_micros) },
  { title: "说明", key: "note", ellipsis: { tooltip: true } },
];

async function loadAll() {
  loading.value = true;
  loadError.value = "";
  try {
    const [ov, pl, us, lg, purchased] = await Promise.all([
      getBillingOverview(),
      getPlans(),
      getBillingUsage(50),
      getBillingLedger(50),
      getPurchasedTerms(),
    ]);
    overview.value = ov;
    plans.value = pl;
    usageRecords.value = us;
    ledgerEntries.value = lg;
    terms.value = purchased;
    settingsForm.alertUSD = ov.account.low_balance_alert_micros / 1_000_000;
  } catch (problem) {
    loadError.value = saveError(problem) || "加载账务数据失败";
  } finally {
    loading.value = false;
  }
}

async function toggleAIEnabled(val: boolean) {
  savingSettings.value = true;
  try {
    await updateBillingSettings({ ai_enabled: val });
    message.success(val ? "已启用 AI 功能" : "已关闭 AI 功能");
    await loadAll();
  } catch (problem) {
    message.error(saveError(problem) || "切换 AI 开关失败");
  } finally {
    savingSettings.value = false;
  }
}

async function saveAlertSettings() {
  savingSettings.value = true;
  try {
    await updateBillingSettings({
      low_balance_alert_micros: Math.round(settingsForm.alertUSD * 1_000_000),
    });
    message.success("余额提醒已保存");
    await loadAll();
  } catch (problem) {
    message.error(saveError(problem) || "保存策略失败");
  } finally {
    savingSettings.value = false;
  }
}

function newCheckoutRequestKey() {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  return Array.from(bytes, b => b.toString(16).padStart(2, "0")).join("");
}

function stripeRequestKey(slot: string, persist: boolean) {
  let key = stripeAttempts.get(slot);
  if (key) return key;

  if (persist && stripeStorageAvailable) {
    try {
      const saved = sessionStorage.getItem(slot);
      if (saved && /^[a-f0-9]{32}$/.test(saved)) {
        key = saved;
      } else {
        key = newCheckoutRequestKey();
        sessionStorage.setItem(slot, key);
      }
    } catch {
      stripeStorageAvailable = false;
    }
  }
  key ??= newCheckoutRequestKey();
  stripeAttempts.set(slot, key);
  return key;
}

function clearStripeRequestKey(slot: string, key: string, persist: boolean) {
  if (stripeAttempts.get(slot) === key) stripeAttempts.delete(slot);
  if (persist && stripeStorageAvailable) {
    try {
      if (sessionStorage.getItem(slot) === key) sessionStorage.removeItem(slot);
    } catch {
      stripeStorageAvailable = false;
    }
  }
}

async function handleCheckout() {
  const provider = activeCheckoutProvider.value;
  const plan = selectedPlan.value;
  const term = plan ? { plan_code: plan.code, months: termMonths.value } : undefined;
  const amountStars = provider === "telegram_stars" ? starsQuote.value : undefined;
  const selection = provider + (term ? "/" + term.plan_code + "/" + term.months : "/wallet") + (amountStars ? "/" + amountStars : "");
  const cents = plan ? (plan.monthly_price_micros / 10_000) * termMonths.value : Math.round((checkoutUSD.value ?? 0) * 100);
  if (!provider || checkingOut.value || cents < 100 || cents > 1_000_000) return;
  const scope = stripeScope.value;
  const scopeVersion = stripeScopeVersion;
  const stripeSlot = provider === "stripe" ? "sakura-billing-stripe-checkout:" + JSON.stringify([scope || scopeVersion, cents, selection]) : "";
  checkingOut.value = true;
  try {
    let requestKey: string;
    if (stripeSlot) {
      checkoutAttempt = undefined;
      requestKey = stripeRequestKey(stripeSlot, !!scope);
    } else {
      if (!checkoutAttempt || checkoutAttempt.cents !== cents || checkoutAttempt.selection !== selection) {
        checkoutAttempt = { cents, selection, key: newCheckoutRequestKey() };
      }
      requestKey = checkoutAttempt.key;
    }
    const result = await startBillingCheckout(provider, cents, requestKey, term, amountStars);
    if (stripeSlot) {
      if (scopeVersion !== stripeScopeVersion) return;
      if (result.status !== "open") clearStripeRequestKey(stripeSlot, requestKey, !!scope);
    }
    if (result.status === "open") {
      checkoutAttempt = undefined;
      window.location.assign(result.url);
    } else if (result.status === "paid") {
      message.success(t("billing.checkout.paid"));
      await loadAll();
    } else {
      message.info(t("billing.checkout.ended"));
    }
  } catch (problem) {
    if (!stripeSlot || scopeVersion === stripeScopeVersion) {
      message.error(saveError(problem) || t("billing.checkout.error"));
    }
  } finally {
    checkingOut.value = false;
  }
}

async function handleRedeem() {
  if (!redeemForm.code.trim() || redeemForm.usd <= 0) {
    message.warning("请输入有效的单号与入账金额");
    return;
  }
  redeeming.value = true;
  try {
    const res = await redeemCredits({
      code: redeemForm.code.trim(),
      credits_micros: Math.round(redeemForm.usd * 1_000_000),
      note: "控制台人工入账",
    });
    message.success(res.data?.already_processed ? "该单号已入账（幂等跳过）" : "Credits 入账成功");
    redeemForm.code = "";
    await loadAll();
  } catch (problem) {
    message.error(saveError(problem) || "入账失败");
  } finally {
    redeeming.value = false;
  }
}

onMounted(loadAll);
</script>

<style scoped>
.page-header {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
  flex-wrap: wrap;
}

.page-title {
  font-size: 20px;
  font-weight: 650;
  color: var(--sb-text);
  line-height: 1.3;
}

.page-subtitle {
  margin-top: 4px;
  font-size: 13px;
  color: var(--sb-text-muted);
}

.metric-value {
  font-size: 22px;
  font-weight: 700;
  color: var(--sb-text);
  font-variant-numeric: tabular-nums;
}

.metric-sub {
  margin-top: 4px;
  font-size: 12px;
  color: var(--sb-text-muted);
}
</style>
