// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package webapi

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (s *Server) registerV1BillingRoutes(mux *http.ServeMux) {
	s.registerV1AIRoutes(mux)
	s.registerRecurringRoutes(mux)
	mux.HandleFunc("GET /api/v1/admin/billing/tenants", s.handleBillingTenants)
	mux.HandleFunc("GET /api/v1/admin/billing/reconciliation", s.handlePlatformReconciliation)
	mux.HandleFunc("POST /api/v1/admin/billing/tenants/{tenant_id}/paid-terms", s.handleOfflinePlan)
	mux.HandleFunc("GET /api/v1/plans", s.handleV1ListPlans)
	mux.HandleFunc("GET /api/v1/billing/overview", s.handleV1BillingOverview)
	mux.HandleFunc("PUT /api/v1/billing/settings", s.handleV1BillingUpdateSettings)
	mux.HandleFunc("GET /api/v1/billing/usage", s.handleV1BillingUsage)
	mux.HandleFunc("GET /api/v1/billing/ledger", s.handleV1BillingLedger)
	mux.HandleFunc("GET /api/v1/billing/purchased-terms", s.handleV1PurchasedTerms)
	mux.HandleFunc("POST /api/v1/billing/checkout", s.handleV1BillingCheckout)
	mux.HandleFunc("POST /api/v1/billing/redeem", s.handleV1BillingRedeem)
	mux.HandleFunc("GET /api/v1/byok/credentials", s.handleV1ListBYOK)
	mux.HandleFunc("POST /api/v1/byok/credentials", s.handleV1CreateBYOK)
	mux.HandleFunc("DELETE /api/v1/byok/credentials/{id}", s.handleV1DeleteBYOK)
	mux.HandleFunc("POST /api/v1/payments/webhook/{provider}", s.handleV1PaymentWebhook)
}

func (s *Server) handleV1ListPlans(w http.ResponseWriter, r *http.Request) {
	var plans []billing.Plan
	var err error
	if s.billingSvc != nil {
		plans, err = s.billingSvc.ListPlans(r.Context())
	} else {
		plans = billing.DefaultPlans()
	}
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "LIST_PLANS_FAILED", "获取套餐列表失败", nil)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": plans}, "")
}

func (s *Server) handleV1BillingOverview(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermAnalyticsRead, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.billingSvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "商业计费服务尚未就绪", nil)
		return
	}
	acc, err := s.billingSvc.EnsureAccount(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "BILLING_ACCOUNT_FAILED", "读取账务账户失败", nil)
		return
	}
	sub, err := s.billingSvc.GetSubscription(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "SUBSCRIPTION_FAILED", "读取订阅信息失败", nil)
		return
	}
	canCheckout := rbac.Authorize(s.rbacSubject(r), rbac.PermBillingManage, rbac.Resource{TenantID: tc.TenantID}) == nil
	var starsPrices map[string]map[string]int64
	if canCheckout {
		starsPrices = s.paymentRouter.StarsPrices()
	}
	writeV1OK(w, http.StatusOK, map[string]any{
		"account":          acc,
		"stripe_checkout":  s.paymentRouter.StripeCheckoutEnabled() && canCheckout,
		"paddle_checkout":  s.paymentRouter.PaddleCheckoutEnabled() && canCheckout,
		"stars_prices":     starsPrices,
		"spendable_micros": acc.SpendableMicros(),
		"subscription":     sub,
		"deploy_mode":      s.deployMode(),
	}, "")
}

func (s *Server) handleV1BillingUpdateSettings(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermBillingManage, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.billingSvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "商业计费服务尚未就绪", nil)
		return
	}
	var patch billing.AccountSettingsPatch
	if err := readJSONBody(r, &patch, 16*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的账务设置参数", nil)
		return
	}
	if patch.AutoTopUpEnabled != nil || patch.AutoTopUpThresholdMicros != nil || patch.AutoTopUpAmountMicros != nil {
		writeV1Error(w, 409, "AUTO_CONSENT_REQUIRED", "请通过自动充值授权页面绑定或变更扣款条件", nil)
		return
	}
	acc, err := s.billingSvc.UpdateAccountSettings(r.Context(), patch)
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "UPDATE_BILLING_FAILED", "更新账务设置失败", nil)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]any{
		"account":          acc,
		"spendable_micros": acc.SpendableMicros(),
	}, "账务与 AI 开关设置已保存")
}

func (s *Server) handleV1BillingUsage(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermAnalyticsRead, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.billingSvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "商业计费服务尚未就绪", nil)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.billingSvc.ListUsageRecords(r.Context(), limit)
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "LIST_USAGE_FAILED", "读取用量明细失败", nil)
		return
	}
	if items == nil {
		items = []billing.UsageRecord{}
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": items}, "")
}

func (s *Server) handleV1BillingLedger(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermAnalyticsRead, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.billingSvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "商业计费服务尚未就绪", nil)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.billingSvc.ListLedgerEntries(r.Context(), limit)
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "LIST_LEDGER_FAILED", "读取账本流水失败", nil)
		return
	}
	if items == nil {
		items = []billing.LedgerEntry{}
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": items}, "")
}

func (s *Server) handleV1PurchasedTerms(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil || rbac.Authorize(s.rbacSubject(r), rbac.PermAnalyticsRead, rbac.Resource{TenantID: tc.TenantID}) != nil {
		writeV1Error(w, 403, "FORBIDDEN", "无权读取账单", nil)
		return
	}
	if s.billingSvc == nil {
		writeV1Error(w, 503, "BILLING_UNAVAILABLE", "服务暂不可用", nil)
		return
	}
	items, err := s.billingSvc.ListPurchasedTerms(r.Context())
	if err != nil {
		writeV1Error(w, 503, "BILLING_UNAVAILABLE", "服务暂不可用", nil)
		return
	}
	writeV1OK(w, 200, map[string]any{"items": items}, "")
}

func (s *Server) handleV1BillingCheckout(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, 401, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if rbac.Authorize(s.rbacSubject(r), rbac.PermBillingManage, rbac.Resource{TenantID: tc.TenantID}) != nil {
		writeV1Error(w, 403, "FORBIDDEN", "当前账户无充值权限", nil)
		return
	}
	if s.paymentRouter == nil {
		writeV1Error(w, 503, "PAYMENT_UNAVAILABLE", "支付服务尚未就绪", nil)
		return
	}
	var body struct {
		Plan     string `json:"plan_code"`
		Months   int    `json:"months"`
		Provider string `json:"provider"`
		Cents    int64  `json:"amount_cents"`
		Stars    int64  `json:"amount_stars"`
	}
	if err := readJSONBody(r, &body, 4096); err != nil {
		writeV1Error(w, 400, "INVALID_JSON", "无效的订单", nil)
		return
	}
	var order *billing.CheckoutOrder
	if body.Stars != 0 {
		if body.Provider != billing.PaymentProviderTelegramStars {
			err = billing.ErrPlanQuote
		} else {
			order, err = s.paymentRouter.CreateStarsPlanCheckout(r.Context(), r.Header.Get("Idempotency-Key"), body.Plan, body.Months, body.Cents, body.Stars)
		}
	} else if body.Plan != "" || body.Months != 0 {
		order, err = s.paymentRouter.CreatePlanCheckout(r.Context(), body.Provider, r.Header.Get("Idempotency-Key"), body.Plan, body.Months, body.Cents)
	} else {
		order, err = s.paymentRouter.CreateCheckout(r.Context(), body.Provider, r.Header.Get("Idempotency-Key"), body.Cents)
	}
	switch {
	case errors.Is(err, billing.ErrPlanQuote), errors.Is(err, billing.ErrInvalidQuote), errors.Is(err, billing.ErrUnknownPaymentProvider), errors.Is(err, billing.ErrPaymentOrderMismatch):
		writeV1Error(w, 400, "INVALID_CHECKOUT", err.Error(), nil)
	case errors.Is(err, billing.ErrCheckoutPending):
		writeV1Error(w, 409, "CHECKOUT_PENDING", billing.ErrCheckoutPending.Error(), nil)
	case err != nil:
		writeV1Error(w, 503, "CHECKOUT_UNAVAILABLE", "暂时无法创建支付订单，请重试", nil)
	default:
		writeV1OK(w, http.StatusCreated, order, "")
	}
}

// handleV1BillingRedeem 支持平台所有者/自部署管理员手动人工充值或兑换码幂等入账（RFC §8.5）。
func (s *Server) handleV1BillingRedeem(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	sub := s.rbacSubject(r)
	if err := rbac.Authorize(sub, rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "人工充值与兑换核销需平台管理员权限", nil)
		return
	}
	if s.paymentRouter == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "PAYMENT_UNAVAILABLE", "支付路由服务尚未就绪", nil)
		return
	}
	var body struct {
		Code          string `json:"code"`
		CreditsMicros int64  `json:"credits_micros"`
		Note          string `json:"note"`
	}
	if err := readJSONBody(r, &body, 16*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的充值请求", nil)
		return
	}
	code := strings.TrimSpace(body.Code)
	if code == "" || body.CreditsMicros <= 0 {
		writeV1Error(w, http.StatusBadRequest, "INVALID_INPUT", "充值编码与金额必须有效", nil)
		return
	}
	res, err := s.paymentRouter.ApplyPaidEvent(r.Context(), billing.PaymentWebhookEvent{
		Provider:        billing.PaymentProviderRedeemCode,
		ExternalOrderID: code,
		TenantID:        tc.TenantID,
		AmountMicros:    body.CreditsMicros,
		Currency:        "USD",
		CreditsMicros:   body.CreditsMicros,
		Note:            body.Note,
	})
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "REDEEM_FAILED", err.Error(), nil)
		return
	}
	writeV1OK(w, http.StatusOK, res, "Credits 入账成功")
}

// ────────────────────────────── /api/v1/byok/credentials ──────────────────────────────

func (s *Server) handleV1ListBYOK(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermBYOKManage, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.byokStore == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "BYOK_UNAVAILABLE", "BYOK 加密凭据库尚未就绪（请检查 SAKURA_MASTER_KEK）", nil)
		return
	}
	items, err := s.byokStore.ListCredentials(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "LIST_BYOK_FAILED", "读取 BYOK 凭据失败", nil)
		return
	}
	if items == nil {
		items = []billing.BYOKCredential{}
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": items, "deploy_mode": s.deployMode(), "outbound_mode": s.byokStore.OutboundMode(tc.TenantID)}, "")
}

func (s *Server) handleV1CreateBYOK(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermBYOKManage, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.byokStore == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "BYOK_UNAVAILABLE", "BYOK 加密凭据库尚未就绪（请检查 SAKURA_MASTER_KEK）", nil)
		return
	}
	var body struct {
		Name          string `json:"name"`
		Provider      string `json:"provider"`
		BaseURL       string `json:"base_url"`
		APIKey        string `json:"api_key"`
		ContextWindow int    `json:"context_window"`
	}
	if err := readJSONBody(r, &body, 32*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的 BYOK 请求", nil)
		return
	}
	cred, err := s.byokStore.SaveCredential(r.Context(), body.Name, body.Provider, body.BaseURL, body.APIKey, body.ContextWindow)
	if err != nil {
		if errors.Is(err, netpolicy.ErrSSRFBlocked) {
			writeV1Error(w, http.StatusForbidden, "SSRF_BLOCKED", err.Error(), nil)
			return
		}
		writeV1Error(w, http.StatusBadRequest, "BYOK_SAVE_FAILED", err.Error(), nil)
		return
	}
	writeV1OK(w, http.StatusCreated, cred, "BYOK 凭据已加密保存")
}

func (s *Server) handleV1DeleteBYOK(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermBYOKManage, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.byokStore == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "BYOK_UNAVAILABLE", "BYOK 加密凭据库尚未就绪", nil)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.byokStore.DeleteCredential(r.Context(), id); err != nil {
		if errors.Is(err, billing.ErrBYOKNotFound) {
			writeV1Error(w, http.StatusNotFound, "BYOK_NOT_FOUND", "BYOK 凭据不存在", nil)
			return
		}
		writeV1Error(w, http.StatusInternalServerError, "BYOK_DELETE_FAILED", "删除 BYOK 凭据失败", nil)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]any{"deleted": true, "id": id}, "BYOK 凭据已删除")
}

// ────────────────────────────── /api/v1/payments/webhook/{provider} ──────────────────────────────

func (s *Server) handleV1PaymentWebhook(w http.ResponseWriter, r *http.Request) {
	if s.paymentRouter == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "PAYMENT_UNAVAILABLE", "支付回调服务尚未就绪", nil)
		return
	}
	provider := strings.ToLower(strings.TrimSpace(r.PathValue("provider")))
	defer r.Body.Close() //nolint:errcheck
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || len(raw) == 0 {
		writeV1Error(w, http.StatusBadRequest, "INVALID_PAYLOAD", "无效的支付回调体", nil)
		return
	}
	sig := strings.TrimSpace(r.Header.Get("X-Sakura-Signature"))
	if sig == "" {
		sig = strings.TrimSpace(r.Header.Get("X-Webhook-Signature"))
	}
	var res *billing.PaymentProcessResult
	if provider == billing.PaymentProviderStripe {
		native := len(r.Header.Values("Stripe-Signature")) > 0
		if native {
			sig = r.Header.Get("Stripe-Signature")
		}
		res, err = s.paymentRouter.HandleStripeWebhook(r.Context(), raw, sig, native)
	} else {
		if provider == billing.PaymentProviderPaddle && s.paymentRouter.PaddleCheckoutEnabled() {
			if paddle := r.Header.Get("Paddle-Signature"); paddle != "" {
				sig = paddle
			}
		}
		res, err = s.paymentRouter.HandleWebhook(r.Context(), provider, raw, sig)
	}
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrUnknownPaymentProvider):
			writeV1Error(w, http.StatusNotFound, "UNKNOWN_PROVIDER", err.Error(), nil)
		case errors.Is(err, billing.ErrInvalidPaymentSignature):
			writeV1Error(w, http.StatusUnauthorized, "INVALID_SIGNATURE", err.Error(), nil)
		case errors.Is(err, billing.ErrPaymentOrderNotFound), errors.Is(err, billing.ErrPaymentOrderMismatch):
			writeV1Error(w, http.StatusConflict, "ORDER_MISMATCH", err.Error(), nil)
		default:
			writeV1Error(w, http.StatusServiceUnavailable, "WEBHOOK_FAILED", "暂时无法处理支付事件", nil)
		}
		return
	}
	writeV1OK(w, http.StatusOK, res, "支付事件已幂等处理")
}
