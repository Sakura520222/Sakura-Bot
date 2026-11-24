// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package webapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (s *Server) rbacSubject(r *http.Request) rbac.Subject {
	u, ok := UserFromContext(r.Context())
	if !ok {
		return rbac.Subject{}
	}
	tc, _ := tenant.FromContext(r.Context())
	return rbac.Subject{
		UserID:          u.UserID,
		TenantID:        tc.TenantID,
		Roles:           tc.Roles,
		IsPlatformOwner: u.IsPlatformOwner,
		Authenticated:   true,
	}
}

// handleV1AuthRefresh 执行 Refresh Token 轮换（吊销旧会话并签发全新 HttpOnly Cookie 令牌对）。
func (s *Server) handleV1AuthRefresh(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.identitySvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUTH_DB_UNAVAILABLE", "身份数据库服务尚未就绪", nil)
		return
	}
	rawRefresh := extractRefreshCookie(r)
	if rawRefresh == "" {
		writeV1Error(w, http.StatusUnauthorized, "REFRESH_TOKEN_MISSING", "缺少有效刷新凭证，请重新登录", nil)
		return
	}
	sess, err := s.identitySvc.RefreshSession(r.Context(), rawRefresh, s.realClientIP(r), r.UserAgent())
	if err != nil {
		if !errors.Is(err, identity.ErrSessionInvalid) {
			// 会话存储暂时不可用：此时无法判断刷新令牌是否有效，不得清除客户端 Cookie 或判定为未登录。
			writeV1Error(w, http.StatusServiceUnavailable, "AUTH_STORE_UNAVAILABLE", "会话存储暂时不可用，请稍后重试", nil)
			return
		}
		s.clearSessionCookies(w, r)
		writeV1Error(w, http.StatusUnauthorized, "SESSION_INVALID", "会话已失效，请重新登录", nil)
		return
	}
	s.setSessionCookie(w, r, sess.AccessToken, int(identity.AccessTokenTTL.Seconds()))
	s.setRefreshCookie(w, r, sess.RefreshToken, int(identity.RefreshTokenTTL.Seconds()))
	writeV1OK(w, http.StatusOK, map[string]any{
		"user_id":           sess.Principal.UserID,
		"username":          sess.Principal.Username,
		"display_name":      sess.Principal.DisplayName,
		"tenant_id":         sess.Principal.TenantID,
		"roles":             sess.Principal.Roles,
		"is_platform_owner": sess.Principal.IsPlatformOwner,
		"csrf_token":        sess.CSRFToken,
	}, "会话已轮换刷新")
}

// handleV1AuthLogoutAll 吊销当前认证用户在全端的所有有效会话。
func (s *Server) handleV1AuthLogoutAll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := UserFromContext(r.Context())
	if !ok {
		writeV1Error(w, http.StatusUnauthorized, "UNAUTHORIZED", "需要登录", nil)
		return
	}
	if s.identitySvc != nil && strings.TrimSpace(u.UserID) != "" {
		_ = s.identitySvc.RevokeAllUserSessions(r.Context(), u.UserID)
	}
	s.clearSessionCookies(w, r)
	writeV1OK(w, http.StatusOK, map[string]any{"logged_out_all": true}, "已全端安全登出")
}

// handleV1AuthRegister 提供 P1 内测邀请制注册：原子消费邀请码并创建独立隔离租户。
func (s *Server) handleV1AuthRegister(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.authLoginRL.Allow(s.realClientIP(r), time.Now().UTC()) {
		w.Header().Set("Retry-After", "60")
		writeV1Error(w, http.StatusTooManyRequests, "RATE_LIMITED", "注册请求过于频繁，请稍后重试", nil)
		return
	}
	if s.identitySvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUTH_DB_UNAVAILABLE", "身份数据库服务尚未就绪", nil)
		return
	}
	var body struct {
		InviteCode  string `json:"invite_code"`
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
		TenantName  string `json:"tenant_name"`
		Locale      string `json:"locale"`
	}
	if err := readJSONBody(r, &body, 32*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的注册请求", nil)
		return
	}
	sess, err := s.identitySvc.RegisterWithInvite(
		r.Context(),
		body.InviteCode, body.Username, body.DisplayName, body.Password,
		body.TenantName, body.Locale,
		s.realClientIP(r), r.UserAgent(),
	)
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrInvalidInviteCode):
			writeV1Error(w, http.StatusForbidden, "INVALID_INVITE_CODE", err.Error(), nil)
		case errors.Is(err, identity.ErrUsernameTaken):
			writeV1Error(w, http.StatusConflict, "USERNAME_TAKEN", err.Error(), nil)
		case errors.Is(err, identity.ErrInvalidUsername), errors.Is(err, identity.ErrWeakPassword):
			writeV1Error(w, http.StatusBadRequest, "INVALID_INPUT", err.Error(), nil)
		default:
			writeV1Error(w, http.StatusInternalServerError, "REGISTER_FAILED", "邀请注册失败", nil)
		}
		return
	}
	s.setSessionCookie(w, r, sess.AccessToken, int(identity.AccessTokenTTL.Seconds()))
	s.setRefreshCookie(w, r, sess.RefreshToken, int(identity.RefreshTokenTTL.Seconds()))
	writeV1OK(w, http.StatusCreated, map[string]any{
		"user_id":           sess.Principal.UserID,
		"username":          sess.Principal.Username,
		"display_name":      sess.Principal.DisplayName,
		"tenant_id":         sess.Principal.TenantID,
		"roles":             sess.Principal.Roles,
		"is_platform_owner": sess.Principal.IsPlatformOwner,
		"csrf_token":        sess.CSRFToken,
	}, "邀请注册成功")
}

// ────────────────────────────── /api/v1/admin/invites ──────────────────────────────

func (s *Server) handleV1AdminListInvites(w http.ResponseWriter, r *http.Request) {
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "仅平台所有者可管理内测邀请码", nil)
		return
	}
	if s.identitySvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUTH_DB_UNAVAILABLE", "身份数据库服务尚未就绪", nil)
		return
	}
	items, err := s.identitySvc.ListInviteCodes(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "LIST_INVITES_FAILED", "查询邀请码失败", nil)
		return
	}
	if items == nil {
		items = []identity.InviteCode{}
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": items}, "")
}

func (s *Server) handleV1AdminCreateInvite(w http.ResponseWriter, r *http.Request) {
	sub := s.rbacSubject(r)
	if err := rbac.Authorize(sub, rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "仅平台所有者可签发内测邀请码", nil)
		return
	}
	if s.identitySvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUTH_DB_UNAVAILABLE", "身份数据库服务尚未就绪", nil)
		return
	}
	var body struct {
		Code     string `json:"code"`
		MaxUses  int    `json:"max_uses"`
		TTLHours int    `json:"ttl_hours"`
	}
	if err := readJSONBody(r, &body, 16*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的请求格式", nil)
		return
	}
	var ttl time.Duration
	if body.TTLHours > 0 {
		ttl = time.Duration(body.TTLHours) * time.Hour
	}
	inv, err := s.identitySvc.CreateInviteCode(r.Context(), sub.UserID, body.Code, body.MaxUses, ttl)
	if err != nil {
		writeV1Error(w, http.StatusBadRequest, "CREATE_INVITE_FAILED", err.Error(), nil)
		return
	}
	writeV1OK(w, http.StatusCreated, inv, "邀请码已创建")
}

func (s *Server) handleV1AdminDisableInvite(w http.ResponseWriter, r *http.Request) {
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "仅平台所有者可停用邀请码", nil)
		return
	}
	if s.identitySvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUTH_DB_UNAVAILABLE", "身份数据库服务尚未就绪", nil)
		return
	}
	code := strings.TrimSpace(r.PathValue("code"))
	if err := s.identitySvc.DisableInviteCode(r.Context(), code); err != nil {
		if errors.Is(err, identity.ErrInvalidInviteCode) {
			writeV1Error(w, http.StatusNotFound, "INVITE_NOT_FOUND", "邀请码不存在", nil)
			return
		}
		writeV1Error(w, http.StatusInternalServerError, "DISABLE_INVITE_FAILED", "停用邀请码失败", nil)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]any{"code": code, "disabled": true}, "邀请码已停用")
}

// ────────────────────────────── /api/v1/communities/* (Bot-First 防抢注接入) ──────────────────────────────

func (s *Server) handleV1ListCommunities(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermAnalyticsRead, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.tenantRepo == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "TENANT_REPO_UNAVAILABLE", "社区仓储服务尚未就绪", nil)
		return
	}
	items, err := s.tenantRepo.ListCommunities(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "LIST_COMMUNITIES_FAILED", "读取社区列表失败", nil)
		return
	}
	if items == nil {
		items = []tenant.Community{}
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": items}, "")
}

func (s *Server) handleV1ListManagedChats(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermAnalyticsRead, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.tenantRepo == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "TENANT_REPO_UNAVAILABLE", "社区仓储服务尚未就绪", nil)
		return
	}
	communityID := strings.TrimSpace(r.PathValue("community_id"))
	all, err := s.tenantRepo.ListManagedChats(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "LIST_CHATS_FAILED", "读取受管群组/频道失败", nil)
		return
	}
	filtered := make([]tenant.ManagedChat, 0, len(all))
	for _, mc := range all {
		if communityID == "" || mc.CommunityID == communityID {
			filtered = append(filtered, mc)
		}
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": filtered}, "")
}

func (s *Server) handleV1CreateBindChallenge(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	sub := s.rbacSubject(r)
	if err := rbac.Authorize(sub, rbac.PermChatBind, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.onboardingSvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "ONBOARDING_UNAVAILABLE", "社区接入服务尚未就绪", nil)
		return
	}
	communityID := strings.TrimSpace(r.PathValue("community_id"))
	var body struct {
		ExpectedTelegramUserID int64  `json:"expected_telegram_user_id"`
		BotUsername            string `json:"bot_username"`
	}
	if err := readJSONBody(r, &body, 16*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的请求格式", nil)
		return
	}
	botUsername := strings.TrimSpace(body.BotUsername)
	if botUsername == "" && s.deps.Config != nil && s.deps.Config.Env != nil {
		botUsername = strings.TrimSpace(s.deps.Config.Env.Get("TELEGRAM_BOT_USERNAME"))
	}
	ch, err := s.onboardingSvc.CreateBindChallenge(r.Context(), communityID, sub.UserID, body.ExpectedTelegramUserID, botUsername)
	if err != nil {
		if errors.Is(err, tenantstore.ErrNotFound) {
			writeV1Error(w, http.StatusNotFound, "COMMUNITY_NOT_FOUND", "目标社区不存在或无权访问", nil)
			return
		}
		writeV1Error(w, http.StatusInternalServerError, "CHALLENGE_CREATE_FAILED", "生成绑定令牌失败", nil)
		return
	}
	writeV1OK(w, http.StatusCreated, ch, "一次性防抢注绑定令牌已生成")
}

func (s *Server) handleV1VerifyAndBindChat(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermChatBind, rbac.Resource{TenantID: tc.TenantID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	// Bot-First 绑定的安全前提是「发起请求的平台账号就是该 Telegram 群的管理员」。
	// 深链 bind_<token> 的 Bot 侧回执流尚未接线（主 Bot 仍走 MTProto，没有对应的分发处理器），
	// 下面的 telegram_user_id 完全由客户端自报，getChatMember 只能证明「某个 Telegram 用户是管理员」，
	// 无法证明其就是当前登录账号——受邀租户因此可以填入他人群组的真实管理员 ID 完成抢注。
	// 在回执流落地前，仅部署所有者（其本就掌控实例与默认租户数据）允许以自报身份完成绑定；
	// 该判断放在消费一次性令牌之前，被拒的请求不会烧掉令牌。
	u, _ := UserFromContext(r.Context())
	if !s.canAccessLegacyAdminAPI(u, tc) {
		writeV1Error(w, http.StatusForbidden, "BIND_RECEIPT_REQUIRED",
			"绑定受管群组需要 Bot 侧回执确认操作者的 Telegram 身份，该流程尚未开放给普通租户", nil)
		return
	}
	if s.onboardingSvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "ONBOARDING_UNAVAILABLE", "社区接入服务尚未就绪", nil)
		return
	}
	var body struct {
		Token          string          `json:"token"`
		TelegramChatID int64           `json:"telegram_chat_id"`
		ChatType       tenant.ChatType `json:"chat_type"`
		Title          string          `json:"title"`
		Username       string          `json:"username"`
		TelegramUserID int64           `json:"telegram_user_id"`
	}
	if err := readJSONBody(r, &body, 32*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的绑定核验请求", nil)
		return
	}
	verifier := s.effectiveChatBindVerifier()
	mc, err := s.onboardingSvc.VerifyAndBindChat(
		r.Context(),
		body.Token, body.TelegramChatID, body.ChatType, body.Title, body.Username, body.TelegramUserID,
		verifier,
	)
	if err != nil {
		switch {
		case errors.Is(err, tenantstore.ErrInvalidBindChallenge):
			writeV1Error(w, http.StatusBadRequest, "INVALID_BIND_CHALLENGE", err.Error(), nil)
		case errors.Is(err, tenantstore.ErrNotChatAdmin), errors.Is(err, rbac.ErrAnonymousAdminBlocked):
			writeV1Error(w, http.StatusForbidden, "CHAT_ADMIN_REQUIRED", err.Error(), nil)
		case errors.Is(err, tenantstore.ErrBotNotReady):
			writeV1Error(w, http.StatusPreconditionFailed, "BOT_NOT_READY", err.Error(), nil)
		case errors.Is(err, tenantstore.ErrChatAlreadyBound):
			writeV1Error(w, http.StatusConflict, "CHAT_ALREADY_BOUND", err.Error(), nil)
		default:
			writeV1Error(w, http.StatusInternalServerError, "CHAT_BIND_FAILED", "绑定受管群组/频道失败", nil)
		}
		return
	}
	writeV1OK(w, http.StatusCreated, mc, "受管频道/群组绑定成功")
}

func (s *Server) effectiveChatBindVerifier() tenantstore.ChatBindVerifier {
	if s.deps.ChatBindVerifier != nil {
		return s.deps.ChatBindVerifier
	}
	if s.deps.DirectBotAPI != nil && s.botToken() != "" {
		return directBotBindVerifier{api: s.deps.DirectBotAPI, token: s.botToken()}
	}
	return nil
}

type directBotBindVerifier struct {
	api   *tg.DirectBotAPI
	token string
}

func (v directBotBindVerifier) VerifyUserAndBot(ctx context.Context, canonicalChatID, telegramUserID int64) (rbac.TelegramMemberStatus, bool, error) {
	member, err := v.api.GetChatMember(ctx, v.token, canonicalChatID, telegramUserID)
	if err != nil {
		return rbac.TelegramMemberStatus{}, false, err
	}
	userStatus := mapTelegramMemberStatus(member)

	me, err := v.api.GetMe(ctx, v.token)
	if err != nil || me == nil || me.ID <= 0 {
		return userStatus, false, err
	}
	botMember, err := v.api.GetChatMember(ctx, v.token, canonicalChatID, me.ID)
	if err != nil {
		return userStatus, false, nil
	}
	botStatus := mapTelegramMemberStatus(botMember)
	return userStatus, botStatus.IsAdmin(), nil
}

func mapTelegramMemberStatus(m *models.ChatMember) rbac.TelegramMemberStatus {
	if m == nil {
		return rbac.TelegramMemberStatus{}
	}
	switch m.Type {
	case models.ChatMemberTypeOwner:
		return rbac.TelegramMemberStatus{Status: "creator", CanManageChat: true, CanPromoteMembers: true, CanRestrictMembers: true, CanDeleteMessages: true}
	case models.ChatMemberTypeAdministrator:
		st := rbac.TelegramMemberStatus{Status: "administrator"}
		if m.Administrator != nil {
			st.CanManageChat = m.Administrator.CanManageChat
			st.CanPromoteMembers = m.Administrator.CanPromoteMembers
			st.CanRestrictMembers = m.Administrator.CanRestrictMembers
			st.CanDeleteMessages = m.Administrator.CanDeleteMessages
		}
		return st
	default:
		return rbac.TelegramMemberStatus{Status: string(m.Type)}
	}
}
