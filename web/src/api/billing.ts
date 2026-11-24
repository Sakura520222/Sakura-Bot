import apiClient from "./client";

interface V1Envelope<T> {
  code: string;
  message?: string;
  data?: T;
  request_id?: string;
}

export interface PlanEntitlements {
  max_communities: number;
  max_managed_chats: number;
  max_members: number;
  max_userbots: number;
  custom_bot: boolean;
  edge_relay: boolean;
  max_forwarding_rules: number;
  max_workflows: number;
  max_wiki_spaces: number;
  custom_domain: boolean;
  storage_mb: number;
  retention_days: number;
}

export interface PlanInfo {
  code: string;
  name: string;
  monthly_price_micros: number;
  monthly_grant_micros: number;
  grace_period_days: number;
  entitlements: PlanEntitlements;
  active: boolean;
}

export interface BillingAccount {
  tenant_id: string;
  available_balance_micros: number;
  reserved_exposure_micros: number;
  credit_limit_micros: number;
  credit_tier: string;
  max_inflight_platform: number;
  ai_enabled: boolean;
  auto_topup_enabled: boolean;
  auto_topup_threshold_micros: number;
  auto_topup_amount_micros: number;
  low_balance_alert_micros: number;
}

export interface SubscriptionInfo {
  tenant_id: string;
  plan_code: string;
  status: "active" | "grace_period" | "downgraded_readonly" | string;
  current_period_start: string;
  current_period_end?: string;
  grace_until?: string;
  plan: PlanInfo;
}

export interface BillingOverview {
  account: BillingAccount;
  spendable_micros: number;
  subscription: SubscriptionInfo;
  deploy_mode: string;
}

export interface UsageRecordItem {
  id: string;
  feature_code: string;
  billing_mode: string;
  provider: string;
  model: string;
  usage_source: string;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  reasoning_tokens: number;
  total_cost_micros: number;
  created_at: string;
}

export interface LedgerEntryItem {
  id: string;
  entry_type: string;
  amount_micros: number;
  balance_after_micros: number;
  note: string;
  created_at: string;
}

export interface BYOKCredentialItem {
  id: string;
  name: string;
  provider: string;
  base_url: string;
  key_hint: string;
  context_window: number;
  enabled: boolean;
  created_at: string;
}

export function formatMicrosUSD(micros: number): string {
  const usd = (micros || 0) / 1_000_000;
  return `$${usd.toFixed(4)}`;
}

export async function getPlans(): Promise<PlanInfo[]> {
  const res = await apiClient.get<V1Envelope<{ items: PlanInfo[] }>>("/v1/plans");
  return res.data?.data?.items ?? [];
}

export async function getBillingOverview(): Promise<BillingOverview> {
  const res = await apiClient.get<V1Envelope<BillingOverview>>("/v1/billing/overview");
  if (!res.data?.data) {
    throw new Error(res.data?.message || "无法读取账务总览");
  }
  return res.data.data;
}

export async function updateBillingSettings(patch: {
  ai_enabled?: boolean;
  auto_topup_enabled?: boolean;
  auto_topup_threshold_micros?: number;
  auto_topup_amount_micros?: number;
  low_balance_alert_micros?: number;
}): Promise<V1Envelope<{ account: BillingAccount; spendable_micros: number }>> {
  const res = await apiClient.put<V1Envelope<{ account: BillingAccount; spendable_micros: number }>>(
    "/v1/billing/settings",
    patch,
  );
  return res.data;
}

export async function getBillingUsage(limit = 50): Promise<UsageRecordItem[]> {
  const res = await apiClient.get<V1Envelope<{ items: UsageRecordItem[] }>>("/v1/billing/usage", {
    params: { limit },
  });
  return res.data?.data?.items ?? [];
}

export async function getBillingLedger(limit = 50): Promise<LedgerEntryItem[]> {
  const res = await apiClient.get<V1Envelope<{ items: LedgerEntryItem[] }>>("/v1/billing/ledger", {
    params: { limit },
  });
  return res.data?.data?.items ?? [];
}

export async function redeemCredits(payload: {
  code: string;
  credits_micros: number;
  note?: string;
}): Promise<V1Envelope<{ order_id: string; already_processed: boolean; balance_after_micros: number }>> {
  const res = await apiClient.post<
    V1Envelope<{ order_id: string; already_processed: boolean; balance_after_micros: number }>
  >("/v1/billing/redeem", payload);
  return res.data;
}

export async function listBYOKCredentials(): Promise<{ items: BYOKCredentialItem[]; deploy_mode: string }> {
  const res = await apiClient.get<V1Envelope<{ items: BYOKCredentialItem[]; deploy_mode: string }>>(
    "/v1/byok/credentials",
  );
  return res.data?.data ?? { items: [], deploy_mode: "self_hosted" };
}

export async function createBYOKCredential(payload: {
  name: string;
  provider: string;
  base_url: string;
  api_key: string;
  context_window?: number;
}): Promise<V1Envelope<BYOKCredentialItem>> {
  const res = await apiClient.post<V1Envelope<BYOKCredentialItem>>("/v1/byok/credentials", payload);
  return res.data;
}

export async function deleteBYOKCredential(id: string): Promise<void> {
  await apiClient.delete(`/v1/byok/credentials/${encodeURIComponent(id)}`);
}
