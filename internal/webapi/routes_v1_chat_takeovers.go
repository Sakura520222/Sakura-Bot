// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (s *Server) chatTakeoverCommunity(w http.ResponseWriter, r *http.Request) (string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return "", false
	}
	community := r.PathValue("community_id")
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermChatBind, rbac.Resource{TenantID: tc.TenantID, CommunityID: community}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", "没有此社区的会话管理权限", nil)
		return "", false
	}
	if s.onboardingSvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "ONBOARDING_UNAVAILABLE", "社区接入服务尚未就绪", nil)
		return "", false
	}
	return community, true
}

func (s *Server) handleV1RequestChatTakeover(w http.ResponseWriter, r *http.Request) {
	community, ok := s.chatTakeoverCommunity(w, r)
	if !ok {
		return
	}
	var body struct {
		Token     string `json:"token"`
		AccountID string `json:"account_id"`
	}
	if err := readJSONStrict(r, &body, 8192); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的接管申请", nil)
		return
	}
	botID, _ := tg.BotIDFromToken(s.botToken())
	verifier := s.effectiveChatBindVerifier(botID)
	var customUsername string
	if body.AccountID != "" {
		if s.deps.CustomBots == nil || s.deps.DirectBotAPI == nil {
			customBotError(w, botingress.ErrCustomInactive)
			return
		}
		account, token, err := s.deps.CustomBots.Binding(r.Context(), body.AccountID)
		if err != nil {
			customBotError(w, err)
			return
		}
		botID, customUsername = account.BotID, account.Username
		verifier = directBotBindVerifier{api: s.deps.DirectBotAPI, token: token, botID: botID}
	}
	request, err := s.onboardingSvc.RequestChatTakeover(r.Context(), community, body.Token, botID, verifier)
	if err != nil {
		var missing *botRightsRequired
		if errors.As(err, &missing) {
			username := customUsername
			if username == "" {
				_, username = s.bindingBot(r.Context())
			}
			writeV1Error(w, http.StatusPreconditionFailed, "BOT_RIGHTS_REQUIRED", "所选机器人缺少 Telegram 管理权限", map[string]string{
				"missing": strings.Join(missing.rights, ","), "grant_url": telegramAdminGrantURL(username, missing.channel, missing.rights),
			})
			return
		}
		writeChatTakeoverError(w, err)
		return
	}
	writeV1OK(w, http.StatusCreated, request, "已提交接管申请")
}

func (s *Server) handleV1ListChatTakeovers(w http.ResponseWriter, r *http.Request) {
	community, ok := s.chatTakeoverCommunity(w, r)
	if !ok {
		return
	}
	number := 1
	if value := r.URL.Query().Get("page"); value != "" {
		var err error
		number, err = strconv.Atoi(value)
		if err != nil {
			writeChatTakeoverError(w, tenantstore.ErrChatTakeoverPage)
			return
		}
	}
	page, err := s.onboardingSvc.ListChatTakeoverPage(r.Context(), community, number)
	if err != nil {
		writeChatTakeoverError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, page, "")
}

func writeChatTakeoverError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, tenantstore.ErrChatTakeoverDenied):
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", "没有此社区的会话管理权限", nil)
	case errors.Is(err, tenantstore.ErrChatCreatorRequired), errors.Is(err, tenantstore.ErrNotChatAdmin):
		writeV1Error(w, http.StatusForbidden, "CHAT_CREATOR_REQUIRED", "仅 Telegram 会话当前创建者可发起接管申请", nil)
	case errors.Is(err, tenantstore.ErrChatTakeoverIdentity):
		writeV1Error(w, http.StatusForbidden, "CHAT_TAKEOVER_IDENTITY_REQUIRED", "请关联当前用于选择会话的 Telegram 账号", nil)
	case errors.Is(err, tenantstore.ErrChatTakeoverMissing):
		writeV1Error(w, http.StatusConflict, "CHAT_TAKEOVER_NOT_AVAILABLE", "该会话当前无需申请接管，请重新核验绑定", nil)
	case errors.Is(err, tenantstore.ErrChatTakeoverPage):
		writeV1Error(w, http.StatusBadRequest, "INVALID_PAGE", "无效的接管通知页码", nil)
	case errors.Is(err, tenantstore.ErrBindReceiptRequired):
		writeV1Error(w, http.StatusConflict, "BIND_RECEIPT_REQUIRED", "请先在 Telegram 中选择要接入的会话", nil)
	case errors.Is(err, tenantstore.ErrInvalidBindChallenge):
		writeV1Error(w, http.StatusBadRequest, "INVALID_BIND_CHALLENGE", "绑定令牌无效或已过期", nil)
	case errors.Is(err, tenantstore.ErrInvalidBindChat):
		writeV1Error(w, http.StatusBadRequest, "INVALID_BIND_CHAT", "Telegram 返回的会话与选择不匹配", nil)
	case errors.Is(err, tenantstore.ErrBotNotReady):
		writeV1Error(w, http.StatusPreconditionFailed, "BOT_NOT_READY", "所选机器人尚未就绪", nil)
	default:
		writeV1Error(w, http.StatusServiceUnavailable, "CHAT_TAKEOVER_FAILED", "暂时无法处理接管申请", nil)
	}
}
