package webapi

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (s *Server) registerRecurringRoutes(m *http.ServeMux) {
	const root = "/api/v1/billing"
	m.HandleFunc("GET "+root+"/payments", s.paymentSummary)
	m.HandleFunc("GET "+root+"/notices/unread", s.paymentUnread)
	m.HandleFunc("GET "+root+"/export", s.paymentExport)
	m.HandleFunc("POST "+root+"/automatic-authorization", s.autoSetup)
	m.HandleFunc("DELETE "+root+"/automatic-authorization", s.autoDisable)
	m.HandleFunc("PUT "+root+"/wallet-renewal", s.walletRenewal)
	m.HandleFunc("POST "+root+"/notices/read", s.readPaymentNotices)
	m.HandleFunc("POST "+root+"/automatic-charges/{order}/review", s.autoReview)
	m.HandleFunc("GET /api/v1/admin/billing/payment-reviews", s.reviewPayments)
	m.HandleFunc("POST /api/v1/admin/billing/payment-reviews/{id}", s.decidePaymentReview)
}
func (s *Server) paymentAccess(w http.ResponseWriter, r *http.Request, perm rbac.Permission) bool {
	w.Header().Set("Cache-Control", "no-store")
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, 401, "UNAUTHORIZED", "需要租户会话", nil)
		return false
	}
	if rbac.Authorize(s.rbacSubject(r), perm, rbac.Resource{TenantID: tc.TenantID}) != nil {
		writeV1Error(w, 403, "FORBIDDEN", "缺少账务权限", nil)
		return false
	}
	if s.paymentRouter == nil || s.billingSvc == nil {
		writeV1Error(w, 503, "BILLING_UNAVAILABLE", "账务服务暂不可用", nil)
		return false
	}
	return true
}
func (s *Server) payProblem(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, billing.ErrAutoConsent):
		writeV1Error(w, 409, "CONSENT_REQUIRED", "需要租户所有者确认最新授权、金额及上限", nil)
	case errors.Is(err, billing.ErrPlanQuote), errors.Is(err, billing.ErrPaymentOrderMismatch):
		writeV1Error(w, 409, "QUOTE_CHANGED", "付款报价或处理状态已改变，请刷新", nil)
	case errors.Is(err, billing.ErrPaymentOrderNotFound):
		writeV1Error(w, 404, "ORDER_NOT_FOUND", "付款记录不存在", nil)
	case errors.Is(err, billing.ErrUnknownPaymentProvider):
		writeV1Error(w, 503, "STRIPE_UNAVAILABLE", "Stripe 托管支付尚未配置", nil)
	case errors.Is(err, billing.ErrInvalidQuote):
		writeV1Error(w, 400, "INVALID_INPUT", "日期、金额或请求参数无效", nil)
	default:
		writeV1Error(w, 503, "PAYMENTS_UNAVAILABLE", "支付通道或账务服务暂不可用", nil)
	}
}
func (s *Server) paymentSummary(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermAnalyticsRead) {
		return
	}
	data, err := s.paymentRouter.Summary(r.Context())
	if err != nil {
		s.payProblem(w, err)
		return
	}
	writeV1OK(w, 200, data, "")
}
func (s *Server) paymentUnread(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermAnalyticsRead) {
		return
	}
	count, err := s.billingSvc.UnreadNotices(r.Context())
	if err != nil {
		s.payProblem(w, err)
		return
	}
	writeV1OK(w, 200, map[string]int{"unread": count}, "")
}
func (s *Server) autoSetup(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermBillingManage) {
		return
	}
	var b billing.AutoTerms
	if readJSONStrict(r, &b, 4096) != nil {
		s.payProblem(w, billing.ErrInvalidQuote)
		return
	}
	out, err := s.paymentRouter.StartAuto(r.Context(), r.Header.Get("Idempotency-Key"), b)
	if err != nil {
		s.payProblem(w, err)
		return
	}
	writeV1OK(w, 201, out, "")
}
func (s *Server) autoDisable(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermBillingManage) {
		return
	}
	if err := s.paymentRouter.DisableAuto(r.Context()); err != nil {
		s.payProblem(w, err)
		return
	}
	writeV1OK(w, 200, map[string]bool{"disabled": true}, "")
}
func (s *Server) walletRenewal(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermBillingManage) {
		return
	}
	var b billing.RenewalChoice
	if readJSONStrict(r, &b, 4096) != nil {
		s.payProblem(w, billing.ErrInvalidQuote)
		return
	}
	if err := s.billingSvc.SetRenewal(r.Context(), b); err != nil {
		s.payProblem(w, err)
		return
	}
	writeV1OK(w, 200, map[string]bool{"saved": true}, "")
}
func (s *Server) readPaymentNotices(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermBillingManage) {
		return
	}
	var b struct {
		IDs []string `json:"ids"`
	}
	if readJSONStrict(r, &b, 4096) != nil {
		s.payProblem(w, billing.ErrInvalidQuote)
		return
	}
	if err := s.billingSvc.ReadNotices(r.Context(), b.IDs); err != nil {
		s.payProblem(w, err)
		return
	}
	writeV1OK(w, 200, map[string]bool{"read": true}, "")
}
func (s *Server) autoReview(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermBillingManage) {
		return
	}
	var b struct {
		Action string `json:"action"`
	}
	if readJSONStrict(r, &b, 2048) != nil || (b.Action != "inspect" && b.Action != "cancel") {
		s.payProblem(w, billing.ErrInvalidQuote)
		return
	}
	if err := s.paymentRouter.ReviewAutoCharge(r.Context(), r.PathValue("order"), b.Action == "cancel", false); err != nil {
		s.payProblem(w, err)
		return
	}
	writeV1OK(w, 200, map[string]bool{"checked": true}, "")
}
func (s *Server) reviewPayments(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermPlatformAdmin) {
		return
	}
	items, err := s.paymentRouter.Reviews(r.Context())
	if err != nil {
		s.payProblem(w, err)
		return
	}
	writeV1OK(w, 200, map[string]any{"items": items}, "")
}
func (s *Server) decidePaymentReview(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermPlatformAdmin) {
		return
	}
	var b struct {
		Action    string `json:"action"`
		Evidence  string `json:"evidence"`
		Revision  int    `json:"revision"`
		Confirmed *int64 `json:"confirmed_cents"`
		Confirm   bool   `json:"confirm"`
	}
	if readJSONStrict(r, &b, 4096) != nil {
		s.payProblem(w, billing.ErrInvalidQuote)
		return
	}
	id := r.PathValue("id")
	u, _ := UserFromContext(r.Context())
	var err error
	switch b.Action {
	case "confirm_adjustment":
		if b.Confirmed == nil {
			err = billing.ErrInvalidQuote
		} else {
			err = s.paymentRouter.ConfirmAdjustment(r.Context(), id, u.UserID, b.Evidence, b.Revision, *b.Confirmed)
		}
	case "honor", "end":
		err = s.paymentRouter.DecideTermReversal(r.Context(), id, b.Action, b.Evidence, u.UserID, b.Revision)
	case "retry":
		err = s.paymentRouter.RetryAdjustment(r.Context(), id)
	case "inspect", "cancel":
		err = s.paymentRouter.ReviewAutoCharge(r.Context(), id, b.Action == "cancel", true)
	case "retirement_reconciled":
		if !u.IsPlatformOwner {
			writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "需要平台所有者权限", nil)
			return
		}
		evidence := strings.TrimSpace(b.Evidence)
		if !b.Confirm || evidence == "" {
			writeV1Error(w, http.StatusBadRequest, "CONFIRMATION_REQUIRED", "请确认已在付款渠道核对并填写依据", nil)
			return
		}
		err = s.paymentRouter.ConfirmPaymentRetirement(r.Context(), id, u.UserID, evidence)
	default:
		err = billing.ErrInvalidQuote
	}
	if err != nil {
		s.payProblem(w, err)
		return
	}
	s.recordAudit(r, "payment.review", id, b.Action, true, "已核对支付状态", 0)
	writeV1OK(w, 200, map[string]bool{"checked": true}, "")
}

type exportWriter struct {
	http.ResponseWriter
	started bool
}

func (w *exportWriter) Write(b []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(b)
}
func (s *Server) paymentExport(w http.ResponseWriter, r *http.Request) {
	if !s.paymentAccess(w, r, rbac.PermAnalyticsRead) {
		return
	}
	q := r.URL.Query()
	from, e1 := time.Parse(time.DateOnly, q.Get("from"))
	to, e2 := time.Parse(time.DateOnly, q.Get("to"))
	kind := q.Get("kind")
	if e1 != nil || e2 != nil || (kind != "ledger" && kind != "usage" && kind != "payments" && kind != "adjustments") {
		s.payProblem(w, billing.ErrInvalidQuote)
		return
	}
	out := &exportWriter{ResponseWriter: w}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=sakura-%s-%s-%s.csv", kind, from.Format(time.DateOnly), to.Format(time.DateOnly)))
	if err := s.billingSvc.Export(r.Context(), out, from, to, kind); err != nil {
		if out.started {
			panic(http.ErrAbortHandler)
		}
		w.Header().Del("Content-Disposition")
		s.payProblem(w, err)
	}
}
