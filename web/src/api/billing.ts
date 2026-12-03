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
  stripe_checkout?: boolean;
  paddle_checkout?: boolean;
  stars_prices?: Record<string, Record<string, number>> | null;
  account: BillingAccount;
  spendable_micros: number;
  subscription: SubscriptionInfo;
  deploy_mode: string;
}

export interface UsageRecordItem {
  community_id?: string;
  managed_chat_id?: string;
  distribution_rule_id?: string;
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
  return `$${usd.toFixed(micros % 100 ? 6 : 4)}`;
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

export interface PurchasedTerm {
  plan_code: string;
  starts_at: number;
  ends_at: number;
  months: number;
  months_granted: number;
  monthly_grant_micros: number;
}

export async function getPurchasedTerms(): Promise<PurchasedTerm[]> {
  const res = await apiClient.get<V1Envelope<{ items: PurchasedTerm[] }>>("/v1/billing/purchased-terms");
  return res.data.data?.items ?? [];
}

export function formatPaymentMicros(micros: number, currency = "USD"): string {
  if (currency === "XTR") return new Intl.NumberFormat().format(micros / 1_000_000) + " XTR";
  return formatMicrosUSD(micros);
}

export type CheckoutProvider = "stripe" | "paddle" | "telegram_stars";
type CheckoutTerminalStatus = "paid" | "failed" | "cancelled";
type CheckoutResult = { status: "open"; url: string } | { status: CheckoutTerminalStatus };

export async function startBillingCheckout(provider: CheckoutProvider, amountCents: number, requestKey: string, term?: { plan_code: string; months: number }, amountStars?: number): Promise<CheckoutResult> {
  const res = await apiClient.post<V1Envelope<{ checkout_url?: string; external_order_id?: string; status?: CheckoutTerminalStatus }>>(
    "/v1/billing/checkout",
    { provider, amount_cents: amountCents, amount_stars: amountStars, ...term },
    { headers: { "Idempotency-Key": requestKey } },
  );
  const data = res.data.data;
  if (provider === "stripe" && (data?.status === "paid" || data?.status === "failed" || data?.status === "cancelled")) {
    return { status: data.status };
  }
  if (!data?.checkout_url) throw new Error("Missing checkout URL");
  const url = new URL(data.checkout_url);
  let valid: boolean;
  if (provider === "stripe") valid = url.origin === "https://checkout.stripe.com";
  else if (provider === "paddle") valid = /^txn_[a-z0-9]{26}$/.test(data.external_order_id ?? "") && url.searchParams.get("_ptxn") === data.external_order_id;
  else valid = url.origin === "https://t.me" && !url.search && !url.hash && /^\/(?:\$|invoice\/)[^/]+$/.test(url.pathname);
  if (!valid || url.protocol !== "https:" || url.username || url.password) throw new Error("Invalid checkout URL");
  return { status: "open", url: url.toString() };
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

export async function listBYOKCredentials(): Promise<{ items: BYOKCredentialItem[]; deploy_mode: string; outbound_mode?: string }> {
  const res = await apiClient.get<V1Envelope<{ items: BYOKCredentialItem[]; deploy_mode: string; outbound_mode?: string }>>(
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

export interface PlatformModelPrice {
  cache_read_micros_per_1m?: number;
  cache_write_micros_per_1m?: number;
  reasoning_micros_per_1m?: number;
  model: string;
  price_version: string;
  input_micros_per_1m: number;
  output_micros_per_1m: number;
}

export interface PublishedModelPrice extends PlatformModelPrice {
  cache_read_micros_per_1m: number;
  cache_write_micros_per_1m: number;
  reasoning_micros_per_1m: number;
  min_reserve_micros: number;
  context_window: number;
}

export async function getPublishedModelPrices() {
  const res = await apiClient.get<V1Envelope<{ configured_model: string; items: PublishedModelPrice[] }>>("/v1/admin/model-prices");
  if (!res.data.data) throw new Error(res.data.message);
  return res.data.data;
}

export interface ConfiguredPriceModel {
  model: string;
  sources: string[];
  purposes: string[];
}

export async function getConfiguredPriceModels(): Promise<ConfiguredPriceModel[]> {
  const res = await apiClient.get<V1Envelope<{items:ConfiguredPriceModel[]}>>("/v1/admin/model-prices/catalog");
  if (!res.data.data) throw new Error(res.data.message);
  return res.data.data.items;
}

export type ModelPriceInput = Omit<PublishedModelPrice, "price_version">;
export async function publishModelPrice(price: ModelPriceInput, key: string, current?: PublishedModelPrice) {
  const headers = current ? { "If-Match": '"'+current.price_version+'"' } : { "If-None-Match":"*" };
  const res=await apiClient.post<V1Envelope<PublishedModelPrice>>("/v1/admin/model-prices",price,{headers:{"Idempotency-Key":key,...headers}});
  return res.data.data;
}
export interface ReviewPrice extends PublishedModelPrice { created_at:string }
export async function getInferenceReviewPrices(id:string):Promise<ReviewPrice[]> {
  const res=await apiClient.get<V1Envelope<{items:ReviewPrice[]}>>("/v1/admin/inference-reviews/"+encodeURIComponent(id)+"/prices");
  if(!res.data.data)throw new Error(res.data.message);
  return res.data.data.items;
}

export interface InferenceReview {
  id: string;
  tenant_id: string;
  billing_mode: string;
  model?: string;
  created_at: string;
  needs_price_version: boolean;
}

export interface Reconciliation {
  action: "waive" | "settle";
  evidence_ref: string;
  price_version?: string;
  usage?: Record<string, number>;
}

export async function getInferenceReviews(after = "") {
  const res = await apiClient.get<V1Envelope<{ items: InferenceReview[]; next: string }>>("/v1/admin/inference-reviews", { params: { after } });
  if (!res.data.data) throw new Error(res.data.message);
  return res.data.data;
}

export async function reconcileInference(id: string, decision: Reconciliation) {
  await apiClient.post(`/v1/admin/inference-reviews/${encodeURIComponent(id)}`, decision);
}

export async function getPlatformModelPrice(): Promise<PlatformModelPrice | null> {
  const res = await apiClient.get<V1Envelope<{ price: PlatformModelPrice | null }>>("/v1/ai/platform-model");
  return res.data.data?.price ?? null;
}

export interface TenantCompletion {
  content: string;
  model: string;
  finish_reason?: string;
  settlement: { total_cost_micros: number; record_id: string };
}

export async function completeTenantPrompt(
  payload: { prompt: string; credential_id?: string; model?: string; price_version?: string },
  requestKey: string,
  signal: AbortSignal,
): Promise<TenantCompletion> {
  const res = await apiClient.post<V1Envelope<TenantCompletion>>("/v1/ai/completions", payload, {
    headers: { "Idempotency-Key": requestKey }, timeout: 0, signal,
  });
  if (!res.data.data) throw new Error(res.data.message);
  return res.data.data;
}
