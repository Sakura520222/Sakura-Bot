// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"net/http"
)

func (s *Server) registerManagedGuard(mux *http.ServeMux) {
	const path = "/api/v1/communities/{community_id}/managed-chats/{asset_id}/guard"
	mux.HandleFunc("GET "+path, s.managedGuardSettings)
	mux.HandleFunc("PUT "+path, s.managedGuardSettings)
	mux.HandleFunc("GET "+path+"/cases", s.managedGuardCases)
	mux.HandleFunc("GET "+path+"/audit", s.managedGuardAudit)
	mux.HandleFunc("GET "+path+"/members", s.searchManagedGroupMembers)
	mux.HandleFunc("GET "+path+"/members/{user}", s.managedGroupMember)
	mux.HandleFunc("GET "+path+"/appeals", s.managedGroupAppeals)
	mux.HandleFunc("GET "+path+"/appeals/{appeal_id}/files/{evidence}/{file}", s.managedGroupAppealFile)
	mux.HandleFunc("POST "+path+"/appeals/{appeal_id}/decision", s.reviewManagedGroupAppeal)
	mux.HandleFunc("GET "+path+"/appeals/{appeal_id}/requests/{request_id}", s.managedGroupAppealRequest)
	mux.HandleFunc("GET "+path+"/subjects/{kind}", s.guardSubjects)
	mux.HandleFunc("PUT "+path+"/subjects/{kind}/{user}", s.guardSubjects)
	mux.HandleFunc("POST "+path+"/cases/{case_id}/review", s.reviewManagedGuardCase)
	s.registerManagedDeletedMemberScans(mux, path)
}
func (s *Server) guardAsset(w http.ResponseWriter, r *http.Request, permission rbac.Permission) (*tenant.ManagedChat, bool) {
	w.Header().Set("Cache-Control", "no-store")
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, 401, "UNAUTHORIZED", "需要有效会话", nil)
		return nil, false
	}
	resource := rbac.Resource{TenantID: tc.TenantID, CommunityID: r.PathValue("community_id")}
	if err := rbac.Authorize(s.rbacSubject(r), permission, resource); err != nil {
		writeV1Error(w, 403, "FORBIDDEN", "缺少此社区的管理权限", nil)
		return nil, false
	}
	if s.deps.ManagedGuard == nil || s.tenantRepo == nil {
		writeV1Error(w, 503, "MANAGED_GUARD_UNAVAILABLE", "托管 Guard 尚未就绪", nil)
		return nil, false
	}
	chat, err := s.tenantRepo.GetManagedChat(r.Context(), r.PathValue("asset_id"))
	if errors.Is(err, tenantstore.ErrNotFound) || err == nil && (chat.CommunityID != resource.CommunityID || !chat.Enabled || (chat.ChatType != tenant.ChatTypeGroup && chat.ChatType != tenant.ChatTypeSupergroup)) {
		writeV1Error(w, 404, "MANAGED_GROUP_NOT_FOUND", "受管群组不存在", nil)
		return nil, false
	}
	if err != nil {
		s.managedGuardError(w, err)
		return nil, false
	}
	return chat, true
}
func (s *Server) managedGuardError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, managedguard.ErrPolicy):
		writeV1Error(w, 400, "INVALID_GUARD_POLICY", "请检查规则数量、类型、表达式及动作。规则不可匹配空文本。", nil)
	case errors.Is(err, managedguard.ErrConflict):
		writeV1Error(w, 409, "GUARD_VERSION_CHANGED", "策略或案件已更新，请重新加载", nil)
	case errors.Is(err, managedguard.ErrAsset):
		writeV1Error(w, 404, "MANAGED_GROUP_NOT_FOUND", "受管群组或案件不存在", nil)
	default:
		writeV1Error(w, 503, "MANAGED_GUARD_UNAVAILABLE", "Guard 服务暂时不可用", nil)
	}
}
func (s *Server) managedGuardSettings(w http.ResponseWriter, r *http.Request) {
	perm := rbac.PermGuardModerate
	if r.Method == http.MethodPut {
		perm = rbac.PermCommunityManage
	}
	chat, ok := s.guardAsset(w, r, perm)
	if !ok {
		return
	}
	var p managedguard.Policy
	var err error
	if r.Method == http.MethodGet {
		p, err = s.deps.ManagedGuard.Policy(r.Context(), *chat)
	} else {
		if err = readJSONStrict(r, &p, 32<<10); err != nil {
			writeV1Error(w, 400, "INVALID_JSON", "策略格式无效", nil)
			return
		}
		if p.Mode != "off" && s.deps.WebhookQueue == nil {
			writeV1Error(w, 409, "MAIN_WEBHOOK_REQUIRED", "请先配置主 Bot Webhook", nil)
			return
		}
		if p.Mode == "delete" {
			botID, ok := tg.BotIDFromToken(s.botToken())
			if !ok || s.deps.DirectBotAPI == nil {
				writeV1Error(w, 503, "GUARD_RIGHTS_UNAVAILABLE", "无法校验 Bot 权限", nil)
				return
			}
			member, err := s.deps.DirectBotAPI.GetChatMember(r.Context(), s.botToken(), chat.TelegramChatID, botID)
			if err != nil {
				writeV1Error(w, 503, "GUARD_RIGHTS_UNAVAILABLE", "无法校验 Bot 权限", nil)
				return
			}
			if !botingress.CanDelete(member, botID, chat.ChatType) {
				writeV1Error(w, 409, "GUARD_DELETE_RIGHT_REQUIRED", "Bot 需要删除该群消息的权限", nil)
				return
			}
		}
		p, err = s.deps.ManagedGuard.Configure(r.Context(), *chat, p)
	}
	if err != nil {
		s.managedGuardError(w, err)
		return
	}
	writeV1OK(w, 200, p, "")
}
func (s *Server) managedGuardCases(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.guardAsset(w, r, rbac.PermGuardModerate)
	if !ok {
		return
	}
	items, err := s.deps.ManagedGuard.Cases(r.Context(), *chat)
	if err != nil {
		s.managedGuardError(w, err)
		return
	}
	writeV1OK(w, 200, map[string]any{"items": items}, "")
}
func (s *Server) managedGuardAudit(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.guardAsset(w, r, rbac.PermGuardModerate)
	if !ok {
		return
	}
	items, err := s.deps.ManagedGuard.Audit(r.Context(), *chat)
	if err != nil {
		s.managedGuardError(w, err)
		return
	}
	writeV1OK(w, 200, map[string]any{"items": items}, "")
}
func (s *Server) reviewManagedGuardCase(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.guardAsset(w, r, rbac.PermGuardModerate)
	if !ok {
		return
	}
	var body struct {
		Update int64 `json:"update_id"`
	}
	if err := readJSONStrict(r, &body, 1024); err != nil || body.Update <= 0 {
		writeV1Error(w, 400, "INVALID_JSON", "请提供案件版本", nil)
		return
	}
	if err := s.deps.ManagedGuard.Review(r.Context(), *chat, r.PathValue("case_id"), body.Update); err != nil {
		s.managedGuardError(w, err)
		return
	}
	writeV1OK(w, 200, map[string]bool{"reviewed": true}, "")
}
