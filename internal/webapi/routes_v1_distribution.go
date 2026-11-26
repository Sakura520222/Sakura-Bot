// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"net/http"
	"strconv"
)

func (s *Server) registerDistribution(mux *http.ServeMux) {
	const p = "/api/v1/communities/{community_id}/forwarding/rules"
	for _, pattern := range []string{"GET " + p, "POST " + p, "PUT " + p + "/{rule_id}", "DELETE " + p + "/{rule_id}", "GET " + p + "/{rule_id}/deliveries", "POST " + p + "/{rule_id}/deliveries/{mapping_id}/retry", "POST " + p + "/{rule_id}/reconcile"} {
		mux.HandleFunc(pattern, s.handleDistribution)
	}
}
func (s *Server) distributionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, distribution.ErrSmartConsent):
		writeV1Error(w, 409, "SMART_AUTHORIZATION", "需要租户所有者授权、已启用 AI 及有效的模型报价或 BYOK 凭据", nil)
	case errors.Is(err, distribution.ErrRule):
		writeV1Error(w, 400, "INVALID_DISTRIBUTION_RULE", "规则参数无效", nil)
	case errors.Is(err, distribution.ErrCycle):
		writeV1Error(w, 409, "DISTRIBUTION_CYCLE", "此规则会形成循环转发", nil)
	case errors.Is(err, distribution.ErrConflict):
		writeV1Error(w, 409, "DISTRIBUTION_CONFLICT", "路由重复、版本已变更或投递不可安全重试", nil)
	case errors.Is(err, distribution.ErrMissing), errors.Is(err, tenantstore.ErrNotFound):
		writeV1Error(w, 404, "DISTRIBUTION_NOT_FOUND", "频道或规则不存在", nil)
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, 409, "DISTRIBUTION_QUOTA", "当前套餐的规则数量已达上限", nil)
	case errors.Is(err, botingress.ErrProtectedChannel):
		writeV1Error(w, 409, "DISTRIBUTION_PROTECTED", "来源频道已开启内容保护", nil)
	case errors.Is(err, botingress.ErrDistributionRights):
		writeV1Error(w, 409, "DISTRIBUTION_RIGHTS", "请检查主 Bot 的频道管理和发布权限", nil)
	default:
		writeV1Error(w, 503, "DISTRIBUTION_UNAVAILABLE", "频道分发暂时不可用", nil)
	}
}
func (s *Server) handleDistribution(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, 401, "UNAUTHORIZED", "需要有效会话", nil)
		return
	}
	c, id := r.PathValue("community_id"), r.PathValue("rule_id")
	perm := rbac.PermContentOperate
	if r.Method == http.MethodDelete {
		perm = rbac.PermRuleDelete
	}
	if rbac.Authorize(s.rbacSubject(r), perm, rbac.Resource{TenantID: tc.TenantID, CommunityID: c}) != nil {
		writeV1Error(w, 403, "FORBIDDEN", "缺少此社区的内容管理权限", nil)
		return
	}
	svc := s.deps.Distribution
	if svc == nil || s.tenantRepo == nil {
		writeV1Error(w, 503, "DISTRIBUTION_UNAVAILABLE", "请启用托管控制面", nil)
		return
	}
	var data any
	code := 200
	switch {
	case r.Method == "GET" && id == "":
		var items []distribution.Rule
		items, err = svc.List(r.Context(), c)
		if !tc.HasRole(tenant.RoleTenantOwner) {
			for i := range items {
				items[i].Smart = nil
			}
		}
		data = map[string]any{"items": items, "sender_ready": s.deps.CheckDistribution != nil}
	case r.Method == "GET":
		var items []distribution.Mapping
		items, err = svc.Mappings(r.Context(), c, id)
		result := map[string]any{"items": items}
		if err == nil && r.URL.Query().Get("usage") == "true" && s.billingSvc != nil && rbac.Authorize(s.rbacSubject(r), rbac.PermBillingManage, rbac.Resource{TenantID: tc.TenantID}) == nil {
			result["usage"], err = s.billingSvc.ForwardingUsage(r.Context(), c, id)
		}
		data = result
	case r.Method == "DELETE":
		var rev int64
		rev, err = strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
		if err != nil {
			err = distribution.ErrRule
		} else {
			err = svc.Remove(r.Context(), c, id, rev)
		}
	case r.PathValue("mapping_id") != "":
		err = svc.Retry(r.Context(), c, id, r.PathValue("mapping_id"))
	case r.Method == "POST" && id != "":
		err = svc.ScheduleReconciliation(r.Context(), c, id)
	default:
		var input struct {
			Source   string                    `json:"source_asset"`
			Target   string                    `json:"target_asset"`
			Mode     string                    `json:"mode"`
			Edits    bool                      `json:"sync_edits"`
			Delete   string                    `json:"delete_policy"`
			Enabled  bool                      `json:"enabled"`
			Revision int64                     `json:"revision"`
			Smart    *distribution.SmartPolicy `json:"smart"`
			Consent  bool                      `json:"consent"`
		}
		if readJSONStrict(r, &input, 4096) != nil {
			err = distribution.ErrRule
			break
		}
		rule := distribution.Rule{ID: id, Source: input.Source, Target: input.Target, Mode: input.Mode, Edits: input.Edits, Delete: input.Delete, Enabled: input.Enabled, Revision: input.Revision}
		rule.Smart, rule.Consent = input.Smart, input.Consent
		if rule.Mode == "smart" && rule.Enabled {
			if rbac.Authorize(s.rbacSubject(r), rbac.PermBillingManage, rbac.Resource{TenantID: tc.TenantID}) != nil {
				writeV1Error(w, 403, "FORBIDDEN", "启用自动付费改写需要租户所有者授权", nil)
				return
			}
			if !rule.Consent || !s.smartModelReady(rule.Smart) {
				err = distribution.ErrSmartConsent
				break
			}
		}
		if rule.Enabled {
			if s.deps.CheckDistribution == nil {
				writeV1Error(w, 409, "MAIN_WEBHOOK_REQUIRED", "请启用主 Bot 的频道分发服务", nil)
				return
			}
			var chats []int64
			for _, asset := range []string{rule.Source, rule.Target} {
				m, e := s.tenantRepo.GetManagedChat(r.Context(), asset)
				if e != nil {
					err = e
					break
				}
				if !m.Enabled || m.CommunityID != c || m.ChatType != tenant.ChatTypeChannel {
					err = distribution.ErrMissing
					break
				}
				chats = append(chats, m.TelegramChatID)
			}
			if err != nil {
				break
			}
			if err = s.deps.CheckDistribution(r.Context(), chats[0], chats[1]); err != nil {
				break
			}
		}
		saved, saveErr := svc.Save(r.Context(), c, rule)
		if !tc.HasRole(tenant.RoleTenantOwner) {
			saved.Smart = nil
		}
		data, err = saved, saveErr
		if id == "" {
			code = 201
		}
	}
	if err != nil {
		s.distributionError(w, err)
		return
	}
	if r.Method != "GET" {
		s.recordAudit(r, "distribution."+r.Method, id, "community="+c, true, "已更新频道分发任务或规则", 0)
	}
	writeV1OK(w, code, data, "")
}
