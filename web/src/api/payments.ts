import { ref } from "vue";
import api from "./client";
export interface AutoState {
  id: string;
  state: string;
  threshold_cents: number;
  amount_cents: number;
  monthly_cap_cents: number;
  accepted_at: number;
  failures: number;
  next_at: number;
}
export interface Renewal {
  version: number;
  state: string;
  plan_code: string;
  months: number;
  cap_cents: number;
  remaining: number;
  term_end: number;
}
export interface PaymentLine {
  id: string;
  provider: string;
  state: string;
  amount_micros: number;
  currency?: string;
  loss_micros: number;
  term_state?: string;
  created_at: string;
}
export interface PaymentNotice {
  id: string;
  kind: string;
  ref: string;
  amount_micros: number;
  currency?: string;
  created_at: number;
  read: boolean;
  forward_usage?: {
    utc_date: string;
    tokens: number;
    threshold: number;
    source: ForwardingUsageChannel;
    target: ForwardingUsageChannel;
  };
}
interface ForwardingUsageChannel {
  id: number;
  username?: string;
  title?: string;
}
export interface Payments {
  stripe: boolean;
  auto: AutoState;
  renewal: Renewal;
  orders: PaymentLine[];
  notices: PaymentNotice[];
  unread: number;
}
export interface FinancialReview {
  id: string;
  tenant_id: string;
  kind: string;
  state: string;
  amount_micros: number;
  currency?: string;
  revision: number;
}
export const unreadPayments = ref(0);
let paymentScope = 0;
export function resetPaymentUnread() {
  paymentScope++;
  unreadPayments.value = 0;
}
export async function refreshPaymentUnread() {
  const scope = paymentScope;
  const { data } = await api.get("/v1/billing/notices/unread");
  if (scope === paymentScope) unreadPayments.value = data.data?.unread || 0;
}
export async function getPayments(signal?: AbortSignal): Promise<Payments> {
  const scope = paymentScope;
  const { data } = await api.get("/v1/billing/payments", { signal });
  if (scope === paymentScope) unreadPayments.value = data.data.unread;
  return data.data;
}
export async function authorizeAuto(
  input: {
    threshold_cents: number;
    amount_cents: number;
    monthly_cap_cents: number;
    agree: boolean;
  },
  key: string,
) {
  const res = await api.post(
    "/v1/billing/automatic-authorization",
    { ...input, terms_version: "wallet-auto-v1" },
    { headers: { "Idempotency-Key": key } },
  );
  const url = new URL(res.data.data.checkout_url);
  if (
    url.protocol !== "https:" ||
    url.host !== "checkout.stripe.com" ||
    url.username ||
    url.password
  ) {
    throw new Error("Invalid Stripe Checkout URL");
  }
  return url.href;
}
export async function disableAuto() {
  await api.delete("/v1/billing/automatic-authorization");
}
export async function setWalletRenewal(input: {
  version: number;
  enabled: boolean;
  plan_code?: string;
  months?: number;
  cap_cents?: number;
  cycles?: number;
  agree?: boolean;
}) {
  await api.put("/v1/billing/wallet-renewal", input);
}
export async function readNotices(ids: string[]) {
  await api.post("/v1/billing/notices/read", { ids });
  await refreshPaymentUnread();
}
export async function inspectAuto(order: string, action: "inspect" | "cancel") {
  await api.post(
    `/v1/billing/automatic-charges/${encodeURIComponent(order)}/review`,
    { action },
  );
}
async function downloadBillingCSV(path: string, params: Record<string, string>, filename: string) {
  const res = await api.get(path, {
    params,
    responseType: "blob",
    timeout: 0,
  });
  if (!String(res.headers["content-type"]).startsWith("text/csv"))
    throw new Error("CSV export failed");
  const url = URL.createObjectURL(res.data);
  try {
    const link = document.createElement("a");
    link.href = url;
    link.download = filename;
    link.click();
  } finally {
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  }
}
export async function exportBill(kind: string, from: string, to: string) {
  await downloadBillingCSV("/v1/billing/export", { kind, from, to }, `sakura-${kind}-${from}-${to}.csv`);
}

export interface ReconciliationGroup {
  source: "live" | "retained";
  provider: string;
  currency: string;
  code: string;
  count: number;
  amount_micros: string;
  wallet_micros?: string;
}

export interface LateProviderEvent {
  reference: string;
  provider: string;
  kind: "paid" | "refund" | "dispute" | "dispute_reversal";
  currency: string;
  amount_micros: string;
  received_at: string;
}

export interface PlatformReconciliation {
  from: string;
  to: string;
  snapshot_at: string;
  wallets: { count: number; balance_micros: string; reserved_micros: string };
  orders: ReconciliationGroup[];
  ledger: ReconciliationGroup[];
  adjustments: ReconciliationGroup[];
  late_provider_events?: LateProviderEvent[];
}

const reconciliationPath = "/v1/admin/billing/reconciliation";

export async function getPlatformReconciliation(from: string, to: string): Promise<PlatformReconciliation> {
  const response = await api.get<{ data: PlatformReconciliation }>(reconciliationPath, { params: { from, to } });
  return response.data.data;
}

export async function downloadPlatformReconciliation(from: string, to: string) {
  await downloadBillingCSV(reconciliationPath, { from, to, format: "csv" }, `sakura-reconciliation-${from}-${to}.csv`);
}
export async function listFinancialReviews(): Promise<FinancialReview[]> {
  return (await api.get("/v1/admin/billing/payment-reviews")).data.data.items;
}
export async function resolveFinancialReview(
  row: FinancialReview,
  action: string,
  evidence: string,
  confirmed_cents?: number,
  confirm?: boolean,
) {
  await api.post(
    "/v1/admin/billing/payment-reviews/" + encodeURIComponent(row.id),
    { action, evidence, revision: row.revision, confirmed_cents, confirm },
  );
}
