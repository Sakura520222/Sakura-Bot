// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (s *Server) authorizeManagedChatAccess(w http.ResponseWriter, r *http.Request) bool {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return false
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermChatBind, rbac.Resource{
		TenantID: tc.TenantID, CommunityID: r.PathValue("community_id"),
	}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return false
	}
	if s.tenantRepo == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "TENANT_REPO_UNAVAILABLE", "社区仓储服务尚未就绪", nil)
		return false
	}
	return true
}

func (s *Server) handleV1RemoveManagedChat(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagedChatAccess(w, r) {
		return
	}
	err := s.tenantRepo.RemoveManagedChat(r.Context(), r.PathValue("community_id"), r.PathValue("asset_id"))
	if errors.Is(err, tenantstore.ErrNotFound) {
		writeV1Error(w, http.StatusNotFound, "MANAGED_CHAT_NOT_FOUND", "受管会话不存在", nil)
		return
	}
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "CHAT_UNBIND_FAILED", "取消接入失败", nil)
		return
	}
	s.recordAudit(r, "managed_chat.remove", r.PathValue("asset_id"), r.PathValue("community_id"), true, "已取消社区接入", 0)
	writeV1OK(w, http.StatusOK, nil, "已取消社区接入")
}

func (s *Server) handleV1ManagedChatPermissions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.authorizeManagedChatAccess(w, r) {
		return
	}
	chat, err := s.tenantRepo.GetManagedChat(r.Context(), r.PathValue("asset_id"))
	switch {
	case errors.Is(err, tenantstore.ErrNotFound), err == nil && chat.CommunityID != r.PathValue("community_id"):
		writeV1Error(w, http.StatusNotFound, "MANAGED_CHAT_NOT_FOUND", "受管会话不存在", nil)
		return
	case err != nil:
		writeV1Error(w, http.StatusInternalServerError, "CHAT_LOOKUP_FAILED", "读取受管会话失败", nil)
		return
	}
	botID, username, token, err := s.managedChatBot(r.Context(), chat.ID)
	if err != nil {
		customBotError(w, err)
		return
	}
	if s.deps.DirectBotAPI == nil || botID <= 0 {
		writeV1Error(w, http.StatusServiceUnavailable, "ONBOARDING_UNAVAILABLE", "主机器人暂时无法核对权限", nil)
		return
	}
	verifier := directBotBindVerifier{api: s.deps.DirectBotAPI, token: token, botID: botID}
	member, err := verifier.botMembership(r.Context(), chat.TelegramChatID)
	if err != nil && !errors.Is(err, tenantstore.ErrBotNotReady) {
		writeV1Error(w, http.StatusBadGateway, "TELEGRAM_PERMISSIONS_UNAVAILABLE", "Telegram 权限暂时无法核对", nil)
		return
	}
	channel := chat.ChatType == tenant.ChatTypeChannel
	missing := tg.MissingCommunityChatRights(member, channel)
	writeV1OK(w, http.StatusOK, map[string]any{
		"missing":   missing,
		"grant_url": telegramAdminGrantURL(username, channel, missing),
	}, "")
}

func (s *Server) managedChatBot(ctx context.Context, assetID string) (int64, string, string, error) {
	if s.deps.ControlPlane || (s.deps.Config != nil && s.deps.Config.InPlaceSaaS()) || s.deps.CustomBots != nil {
		accountID, err := s.tenantRepo.BoundCustomBot(ctx, assetID)
		if err != nil {
			return 0, "", "", err
		}
		if accountID != "" {
			if s.deps.CustomBots == nil {
				return 0, "", "", botingress.ErrCustomUnavailable
			}
			account, token, err := s.deps.CustomBots.Binding(ctx, accountID)
			if err != nil {
				return 0, "", "", err
			}
			return account.BotID, account.Username, token, nil
		}
	}
	id, username := s.bindingBot(ctx)
	return id, username, s.botToken(), nil
}

func telegramAdminGrantURL(username string, channel bool, missing []string) string {
	if username == "" || len(missing) == 0 {
		return ""
	}
	start := "startgroup"
	if channel {
		start = "startchannel"
	}
	return "https://t.me/" + username + "?" + start + "&admin=" + strings.Join(missing, "+")
}
