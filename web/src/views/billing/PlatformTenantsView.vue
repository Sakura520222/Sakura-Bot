<template>
  <section>
    <h2 class="page-title">{{ t("platform.terms.title") }}</h2>
    <n-card size="small" :title="t('platform.terms.receipt')">
      <n-form label-placement="top">
        <n-form-item :label="t('platform.terms.tenant')">
          <n-select v-model:value="tenantID" filterable :options="tenantOptions" :loading="loading" />
        </n-form-item>
        <n-button v-if="next" size="small" :loading="loading" @click="load(next)">{{ t("platform.terms.more") }}</n-button>
        <n-text v-if="selectedTenant" depth="3">{{ selectedTenant.id }} · {{ selectedTenant.plan_code }} {{ selectedTenant.period_end || "" }}</n-text>
        <n-form-item :label="t('billing.term.purchase')">
          <n-select v-model:value="planCode" :options="planOptions" />
        </n-form-item>
        <n-form-item :label="t('billing.term.duration')">
          <n-select v-model:value="months" :options="monthOptions" />
        </n-form-item>
        <n-form-item :label="t('platform.terms.reference')"><n-input v-model:value="reference" :maxlength="96" /></n-form-item>
        <n-form-item :label="t('platform.terms.received')"><n-input-number v-model:value="received" :precision="2" :min="0" /></n-form-item>
        <n-space align="center">
          <n-text v-if="planCode">{{ t("billing.term.total") }} · {{ formatMicrosUSD(expected * 10000) }}</n-text>
          <n-popconfirm @positive-click="confirm">
            <template #trigger>
              <n-button type="primary" :disabled="!valid" :loading="saving">{{ t("platform.terms.confirm") }}</n-button>
            </template>
            {{ t("platform.terms.proof") }}
          </n-popconfirm>
        </n-space>
      </n-form>
      <n-alert v-if="error" type="error" class="mt-md">{{ error }}</n-alert>
    </n-card>
    <PlatformReconciliationPanel class="mt-md" />
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useMessage } from "naive-ui";
import api from "@/api/client";
import { formatMicrosUSD, getPlans, type PlanInfo } from "@/api/billing";
import { saveError } from "@/composables/autosave";
import { useI18n } from "@/i18n";
import PlatformReconciliationPanel from "./PlatformReconciliationPanel.vue";

interface Tenant { id: string; name: string; plan_code: string; period_end?: string }
const { t } = useI18n();
const message = useMessage();
const tenants = ref<Tenant[]>([]);
const plans = ref<PlanInfo[]>([]);
const tenantID = ref("");
const planCode = ref("");
const months = ref(1);
const received = ref<number | null>(null);
const reference = ref("");
const next = ref("");
const loading = ref(false);
const saving = ref(false);
const error = ref("");
const selectedTenant = computed(() => tenants.value.find(v => v.id === tenantID.value));
const tenantOptions = computed(() => tenants.value.map(v => ({ label: v.name + " · " + v.id, value: v.id })));
const planOptions = computed(() => plans.value.filter(p => p.active && p.monthly_price_micros > 0).map(p => ({ label: p.name, value: p.code })));
const monthOptions = computed(() => [{label:t("billing.term.month"),value:1},{label:t("billing.term.year"),value:12}]);
const expected = computed(() => ((plans.value.find(p => p.code === planCode.value)?.monthly_price_micros ?? 0) / 10000) * months.value);
const valid = computed(() => tenantID.value && expected.value > 0 && Math.round((received.value ?? 0) * 100) === expected.value && /^[A-Za-z0-9][A-Za-z0-9._/-]{0,95}$/.test(reference.value.trim()));

async function load(after = "") {
  if (loading.value) return;
  loading.value = true;
  error.value = "";
  try {
    const { data } = await api.get<{ data: { items: Tenant[]; next: string } }>("/v1/admin/billing/tenants", { params: { after } });
    tenants.value = after ? tenants.value.concat(data.data.items) : data.data.items;
    next.value = data.data.next;
    if (!plans.value.length) plans.value = await getPlans();
  } catch (problem) {
    error.value = saveError(problem) || t("platform.terms.error");
  } finally {
    loading.value = false;
  }
}

async function confirm() {
  if (!valid.value || saving.value) return;
  saving.value = true;
  error.value = "";
  try {
    await api.post("/v1/admin/billing/tenants/" + encodeURIComponent(tenantID.value) + "/paid-terms", {
      plan_code: planCode.value, months: months.value, reference: reference.value.trim(), amount_cents: expected.value,
    });
    reference.value = "";
    received.value = null;
    message.success(t("platform.terms.saved"));
    await load();
  } catch (problem) {
    error.value = saveError(problem) || t("platform.terms.error");
  } finally {
    saving.value = false;
  }
}
onMounted(() => load());
</script>
