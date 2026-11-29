// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

type analyticsCommunity struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (s *Server) handleV1Analytics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	tenantResource := rbac.Resource{TenantID: tc.TenantID}
	if rbac.Authorize(s.rbacSubject(r), rbac.PermAnalyticsRead, tenantResource) != nil && !tc.HasRole(tenant.RoleCommunityMember) {
		writeV1Error(w, http.StatusForbidden, "ANALYTICS_DENIED", "当前成员不能读取运营分析", nil)
		return
	}
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		days, err = strconv.Atoi(raw)
		if err != nil || days < 1 || days > 90 {
			writeV1Error(w, http.StatusBadRequest, "ANALYTICS_DAYS", "统计周期必须在 1 至 90 天之间", nil)
			return
		}
	}
	if s.tenantRepo == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "TENANT_REPO_UNAVAILABLE", "社区仓储服务尚未就绪", nil)
		return
	}
	items, err := s.tenantRepo.ListCommunities(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "ANALYTICS_READ_FAILED", "读取运营分析失败", nil)
		return
	}
	selected := strings.TrimSpace(r.URL.Query().Get("community_id"))
	communities := make([]analyticsCommunity, 0, len(items))
	scope := make([]tenant.Community, 0, len(items))
	for _, item := range items {
		resource := rbac.Resource{TenantID: tc.TenantID, CommunityID: item.ID}
		if rbac.Authorize(s.rbacSubjectForCommunity(r, item.ID), rbac.PermAnalyticsRead, resource) != nil {
			continue
		}
		communities = append(communities, analyticsCommunity{ID: item.ID, Name: item.Name})
		if selected == "" || selected == item.ID {
			scope = append(scope, item)
		}
	}
	if selected != "" && len(scope) == 0 {
		writeV1Error(w, http.StatusNotFound, "ANALYTICS_COMMUNITY_MISSING", "当前租户中没有可查看的该社区", nil)
		return
	}
	report, err := s.tenantRepo.Activity(r.Context(), scope, days, time.Now())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "ANALYTICS_READ_FAILED", "读取运营分析失败", nil)
		return
	}
	writeV1OK(w, http.StatusOK, struct {
		Communities []analyticsCommunity `json:"communities"`
		CommunityID string               `json:"community_id"`
		Days        int                  `json:"days"`
		tenantstore.ActivityReport
	}{communities, selected, days, report}, "")
}
