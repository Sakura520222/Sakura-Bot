// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
)

func (s *Server) billingOperator(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, 403, "PLATFORM_ADMIN_REQUIRED", "需要平台所有者权限", nil)
		return false
	}
	if s.billingSvc == nil || s.paymentRouter == nil {
		writeV1Error(w, 503, "BILLING_UNAVAILABLE", "账务服务尚未就绪", nil)
		return false
	}
	return true
}

func (s *Server) handlePlatformReconciliation(w http.ResponseWriter, r *http.Request) {
	if !s.billingOperator(w, r) {
		return
	}
	q := r.URL.Query()
	format := q.Get("format")
	if format != "" && format != "json" && format != "csv" {
		writeV1Error(w, http.StatusBadRequest, "INVALID_REPORT_FORMAT", "请选择 JSON 或 CSV 格式", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	report, err := s.billingSvc.ReconcilePlatform(ctx, q.Get("from"), q.Get("to"))
	if errors.Is(err, billing.ErrReconciliationDateRange) {
		writeV1Error(w, http.StatusBadRequest, "INVALID_DATE_RANGE", "请选择有效的 UTC 日期范围，最长 366 天", nil)
		return
	}
	if err != nil {
		writeV1Error(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "暂时无法生成平台对账报表", nil)
		return
	}
	if format != "csv" {
		writeV1OK(w, http.StatusOK, report, "")
		return
	}
	var data bytes.Buffer
	if err := report.WriteCSV(&data); err != nil {
		writeV1Error(w, http.StatusServiceUnavailable, "BILLING_UNAVAILABLE", "暂时无法生成平台对账报表", nil)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=sakura-reconciliation-%s-%s.csv", report.From, report.To))
	_, _ = data.WriteTo(w)
}

func (s *Server) handleBillingTenants(w http.ResponseWriter, r *http.Request) {
	if !s.billingOperator(w, r) {
		return
	}
	after := r.URL.Query().Get("after")
	if len(after) > 32 {
		writeV1Error(w, 400, "INVALID_CURSOR", "无效的游标", nil)
		return
	}
	items, err := s.billingSvc.OperationsTenants(r.Context(), after)
	if err != nil {
		writeV1Error(w, 503, "BILLING_UNAVAILABLE", "无法读取租户账务信息", nil)
		return
	}
	next := ""
	if len(items) > 50 {
		items = items[:50]
		next = items[49].ID
	}
	writeV1OK(w, 200, map[string]any{"items": items, "next": next}, "")
}

func (s *Server) handleOfflinePlan(w http.ResponseWriter, r *http.Request) {
	if !s.billingOperator(w, r) {
		return
	}
	var body struct {
		Reference string `json:"reference"`
		Plan      string `json:"plan_code"`
		Months    int    `json:"months"`
		Cents     int64  `json:"amount_cents"`
	}
	if err := readJSONStrict(r, &body, 4096); err != nil {
		writeV1Error(w, 400, "INVALID_JSON", "无效的订阅记录", nil)
		return
	}
	operator := s.rbacSubject(r)
	res, err := s.paymentRouter.ConfirmOfflinePlan(r.Context(), operator.UserID, r.PathValue("tenant_id"), body.Plan, body.Reference, body.Months, body.Cents)
	if errors.Is(err, billing.ErrPlanQuote) || errors.Is(err, billing.ErrPaymentOrderMismatch) {
		writeV1Error(w, 409, "INVALID_PLAN_RECEIPT", "请核对租户、收款编号、实际金额和套餐期限", nil)
		return
	}
	if err != nil {
		writeV1Error(w, 503, "BILLING_UNAVAILABLE", "暂时无法确认订阅收款", nil)
		return
	}
	writeV1OK(w, 200, res, "已核销订阅收款")
}
