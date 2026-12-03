// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (s *Server) registerOperationAudit(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/team/audit-events", s.handleTenantOperationAudit)
	mux.HandleFunc("GET /api/v1/admin/audit-events", s.handlePlatformOperationAudit)
}

func (s *Server) handleTenantOperationAudit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := UserFromContext(r.Context())
	tc, scoped := tenant.FromContext(r.Context())
	if !ok || !scoped || u.CSRFToken == "" || !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
		writeV1Error(w, http.StatusForbidden, "TENANT_ADMIN_REQUIRED", "需要租户管理权限", nil)
		return
	}
	if expected := strings.TrimSpace(r.Header.Get("X-Tenant-ID")); expected != "" && expected != tc.TenantID {
		writeV1Error(w, http.StatusConflict, "TENANT_CHANGED", "当前租户已切换，请刷新页面", nil)
		return
	}
	if s.deployMode() != deployModeSaaS || s.deps.DB == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUDIT_UNAVAILABLE", "审计记录暂不可用", nil)
		return
	}
	page, err := audit.ListTenant(r.Context(), s.deps.DB.PlatformDB(), r.URL.Query().Get("before"))
	writeOperationAuditPage(w, page, err)
}

func (s *Server) handlePlatformOperationAudit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := UserFromContext(r.Context())
	if !ok || !u.IsPlatformOwner || u.CSRFToken == "" {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "需要平台所有者权限", nil)
		return
	}
	if s.deployMode() != deployModeSaaS || s.deps.DB == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUDIT_UNAVAILABLE", "审计记录暂不可用", nil)
		return
	}
	page, err := audit.ListPlatform(r.Context(), s.deps.DB.PlatformDB(), r.URL.Query().Get("before"))
	writeOperationAuditPage(w, page, err)
}

func writeOperationAuditPage(w http.ResponseWriter, page audit.Page, err error) {
	if errors.Is(err, audit.ErrCursor) {
		writeV1Error(w, http.StatusBadRequest, "AUDIT_CURSOR_INVALID", "无效的审计游标", nil)
		return
	}
	if err != nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUDIT_UNAVAILABLE", "审计记录暂不可用", nil)
		return
	}
	writeV1OK(w, http.StatusOK, page, "")
}

func (s *Server) sessionAuditContext(r *http.Request, action string) context.Context {
	if s.deployMode() == deployModeSaaS {
		return identity.WithSessionAudit(r.Context(), action)
	}
	return r.Context()
}

func (s *Server) platformOperationAuditContext(r *http.Request, actor string) context.Context {
	if s.deployMode() == deployModeSaaS {
		return identity.WithPlatformOperationAudit(r.Context(), actor)
	}
	return r.Context()
}

func (s *Server) recordDeniedPasswordLogin(r *http.Request) {
	if s.deployMode() != deployModeSaaS || s.deps.DB == nil {
		return
	}
	if err := audit.AppendPlatform(r.Context(), s.deps.DB.PlatformDB(), audit.Entry{Action: "auth.login"}); err != nil && s.logger != nil {
		s.logger.WarnContext(r.Context(), "登录失败审计写入失败", "error_type", fmt.Sprintf("%T", err))
	}
}
