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
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (s *Server) rbacSubject(r *http.Request) rbac.Subject {
	return s.rbacSubjectForCommunity(r, r.PathValue("community_id"))
}

func (s *Server) rbacSubjectForCommunity(r *http.Request, communityID string) rbac.Subject {
	u, ok := UserFromContext(r.Context())
	if !ok {
		return rbac.Subject{}
	}
	tc, _ := tenant.FromContext(r.Context())
	roles := tc.Roles
	if tc.HasRole(tenant.RoleCommunityMember) {
		roles = []string{tenant.RoleCommunityMember}
		if role := tc.CommunityRoles[communityID]; role != "" {
			roles = append(roles, role)
		}
	}
	return rbac.Subject{
		UserID:          u.UserID,
		TenantID:        tc.TenantID,
		Roles:           roles,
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
	sess, err := s.identitySvc.RefreshSession(s.sessionAuditContext(r, "auth.refresh"), rawRefresh, s.realClientIP(r), r.UserAgent())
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
	if !s.consoleOwnerAuthorized(r, &sess.Principal) {
		_ = s.identitySvc.RevokeAccessSession(r.Context(), sess.AccessToken)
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
		if err := s.identitySvc.RevokeAllUserSessions(s.sessionAuditContext(r, "auth.logout_all"), u.UserID); err != nil {
			writeSessionRevokeError(w)
			return
		}
	}
	s.clearSessionCookies(w, r)
	writeV1OK(w, http.StatusOK, map[string]any{"logged_out_all": true}, "已全端安全登出")
}

// handleV1AuthRegister 创建个人租户，并按公开策略或邀请码校验注册资格。
func (s *Server) handleV1AuthRegister(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.allowIP(w, r, s.signupAttemptRL, "signup", "请求过于频繁，请稍后重试", time.Now().UTC()) {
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
	sess, err := s.identitySvc.RegisterLocal(
		s.sessionAuditContext(r, "auth.register"),
		body.InviteCode, body.Username, body.DisplayName, body.Password,
		body.TenantName, body.Locale,
		s.realClientIP(r), r.UserAgent(), s.deployMode() == deployModeSaaS,
	)
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrInvalidInviteCode):
			writeV1Error(w, http.StatusForbidden, "INVALID_INVITE_CODE", err.Error(), nil)
		case errors.Is(err, identity.ErrSignupLimited):
			w.Header().Set("Retry-After", strconv.FormatInt(3600-time.Now().Unix()%3600, 10))
			writeV1Error(w, http.StatusTooManyRequests, "PUBLIC_SIGNUP_LIMIT", err.Error(), nil)
		case errors.Is(err, identity.ErrUsernameTaken):
			writeV1Error(w, http.StatusConflict, "USERNAME_TAKEN", err.Error(), nil)
		case errors.Is(err, identity.ErrInvalidUsername), errors.Is(err, identity.ErrWeakPassword):
			writeV1Error(w, http.StatusBadRequest, "INVALID_INPUT", err.Error(), nil)
		case errors.Is(err, identity.ErrSessionAudit):
			writeV1Error(w, http.StatusServiceUnavailable, "AUTH_STORE_UNAVAILABLE", "注册服务暂时不可用，请稍后重试", nil)
		default:
			writeV1Error(w, http.StatusInternalServerError, "REGISTER_FAILED", "暂时无法完成注册", nil)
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
	}, "注册成功")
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
	// Cap the conversion at the largest integral hour representable in time.Duration.
	if body.TTLHours < 0 || int64(body.TTLHours) > int64((time.Duration(1<<63-1))/time.Hour) || body.MaxUses < 0 {
		writeV1Error(w, http.StatusBadRequest, "INVALID_INVITE_LIMITS", "邀请码有效期或次数无效", nil)
		return
	}
	var ttl time.Duration
	if body.TTLHours > 0 {
		ttl = time.Duration(body.TTLHours) * time.Hour
	}
	inv, err := s.identitySvc.CreateInviteCode(s.platformOperationAuditContext(r, sub.UserID), sub.UserID, body.Code, body.MaxUses, ttl)
	if err != nil {
		if errors.Is(err, identity.ErrPlatformOperationAudit) {
			writePlatformOperationAuditError(w)
			return
		}
		writeV1Error(w, http.StatusBadRequest, "CREATE_INVITE_FAILED", err.Error(), nil)
		return
	}
	if s.deployMode() != deployModeSaaS {
		s.recordAudit(r, "platform_invite.create", "", "", true, "已创建注册邀请码", 0)
	}
	writeV1OK(w, http.StatusCreated, inv, "邀请码已创建")
}

func (s *Server) handleV1AdminDisableInvite(w http.ResponseWriter, r *http.Request) {
	sub := s.rbacSubject(r)
	if err := rbac.Authorize(sub, rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "仅平台所有者可停用邀请码", nil)
		return
	}
	if s.identitySvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUTH_DB_UNAVAILABLE", "身份数据库服务尚未就绪", nil)
		return
	}
	code := strings.TrimSpace(r.PathValue("code"))
	if err := s.identitySvc.DisableInviteCode(s.platformOperationAuditContext(r, sub.UserID), code); err != nil {
		if errors.Is(err, identity.ErrPlatformOperationAudit) {
			writePlatformOperationAuditError(w)
			return
		}
		if errors.Is(err, identity.ErrInvalidInviteCode) {
			writeV1Error(w, http.StatusNotFound, "INVITE_NOT_FOUND", "邀请码不存在", nil)
			return
		}
		writeV1Error(w, http.StatusInternalServerError, "DISABLE_INVITE_FAILED", "停用邀请码失败", nil)
		return
	}
	if s.deployMode() != deployModeSaaS {
		s.recordAudit(r, "platform_invite.disable", "", "", true, "已停用注册邀请码", 0)
	}
	writeV1OK(w, http.StatusOK, map[string]any{"code": code, "disabled": true}, "邀请码已停用")
}

func writePlatformOperationAuditError(w http.ResponseWriter) {
	writeV1Error(w, http.StatusServiceUnavailable, "OPERATION_AUDIT_UNAVAILABLE", "暂时无法保存操作审计，请稍后重试", nil)
}

// ────────────────────────────── /api/v1/communities/* (Bot-First 防抢注接入) ──────────────────────────────

func (s *Server) handleV1ListCommunities(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermAnalyticsRead, rbac.Resource{TenantID: tc.TenantID}); err != nil && !tc.HasRole(tenant.RoleCommunityMember) {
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
	canBind := s.onboardingSvc != nil && rbac.Authorize(s.rbacSubject(r), rbac.PermChatBind, rbac.Resource{TenantID: tc.TenantID}) == nil
	if tc.HasRole(tenant.RoleCommunityMember) {
		visible := make([]tenant.Community, 0, len(tc.CommunityRoles))
		for _, community := range items {
			if role := tc.CommunityRoles[community.ID]; role != "" {
				visible = append(visible, community)
				if role == tenant.RoleCommunityAdmin && s.onboardingSvc != nil {
					canBind = true
				}
			}
		}
		items = visible
	}
	var customBots []botingress.CustomAccount
	if canBind && s.deps.CustomBots != nil {
		customBots, err = s.deps.CustomBots.List(r.Context(), true)
		if err != nil {
			customBotError(w, err)
			return
		}
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": items, "can_bind_chats": canBind, "custom_bots": customBots, "community_roles": tc.CommunityRoles, "hosted_assistant_available": s.deps.HostedAssistant != nil, "managed_guard_available": s.deps.ManagedGuard != nil, "media_available": s.deps.MediaAssets != nil}, "")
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
	filtered, err := s.tenantRepo.ListCommunityChats(r.Context(), communityID)
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "LIST_CHATS_FAILED", "读取受管群组/频道失败", nil)
		return
	}
	if filtered == nil {
		filtered = []tenant.ManagedChat{}
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": filtered}, "")
}

func (s *Server) handleV1CreateBindChallenge(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	communityID := r.PathValue("community_id")
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermChatBind, rbac.Resource{TenantID: tc.TenantID, CommunityID: communityID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.onboardingSvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "ONBOARDING_UNAVAILABLE", "社区接入服务尚未就绪", nil)
		return
	}
	var body struct {
		AccountID string `json:"account_id"`
	}
	if r.ContentLength != 0 {
		if err := readJSONBody(r, &body, 16*1024); err != nil {
			writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的请求格式", nil)
			return
		}
	}
	var botID int64
	var botUsername string
	if body.AccountID != "" {
		if s.deps.CustomBots == nil {
			customBotError(w, botingress.ErrCustomInactive)
			return
		}
		a, _, err := s.deps.CustomBots.Binding(r.Context(), body.AccountID)
		if err != nil {
			customBotError(w, err)
			return
		}
		botID, botUsername = a.BotID, a.Username
	} else {
		botID, botUsername = s.bindingBot(r.Context())
	}
	ch, err := s.onboardingSvc.CreateBindChallenge(r.Context(), communityID, botID, botUsername)
	if err != nil {
		if errors.Is(err, tenantstore.ErrNotFound) {
			writeV1Error(w, http.StatusNotFound, "COMMUNITY_NOT_FOUND", "目标社区不存在或无权访问", nil)
			return
		}
		if errors.Is(err, tenantstore.ErrBotNotReady) {
			writeV1Error(w, http.StatusServiceUnavailable, "ONBOARDING_UNAVAILABLE", "主机器人暂时无法接收绑定请求", nil)
			return
		}
		writeV1Error(w, http.StatusInternalServerError, "CHALLENGE_CREATE_FAILED", "生成绑定令牌失败", nil)
		return
	}
	writeV1OK(w, http.StatusCreated, ch, "一次性防抢注绑定令牌已生成")
}

func (s *Server) handleV1VerifyAndBindChat(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	communityID := r.PathValue("community_id")
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermChatBind, rbac.Resource{TenantID: tc.TenantID, CommunityID: communityID}); err != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", err.Error(), nil)
		return
	}
	if s.onboardingSvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "ONBOARDING_UNAVAILABLE", "社区接入服务尚未就绪", nil)
		return
	}
	var body struct {
		Token     string `json:"token"`
		AccountID string `json:"account_id"`
	}
	if err := readJSONBody(r, &body, 32*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的绑定核验请求", nil)
		return
	}
	botID, _ := tg.BotIDFromToken(s.botToken())
	service := s.onboardingSvc
	verifier := s.effectiveChatBindVerifier(botID)
	var customUsername string
	if body.AccountID != "" {
		if s.deps.CustomBots == nil {
			customBotError(w, botingress.ErrCustomInactive)
			return
		}
		account, token, err := s.deps.CustomBots.Binding(r.Context(), body.AccountID)
		if err != nil {
			customBotError(w, err)
			return
		}
		botID, customUsername = account.BotID, account.Username
		if s.deps.DirectBotAPI == nil {
			customBotError(w, botingress.ErrCustomUnavailable)
			return
		}
		verifier = directBotBindVerifier{api: s.deps.DirectBotAPI, token: token, botID: botID}
		service = service.WithChatBinding(s.deps.CustomBots.Attach(account))
	}
	mc, err := service.VerifyAndBindChat(
		r.Context(), communityID, body.Token, botID, verifier,
	)
	if err != nil {
		var missing *botRightsRequired
		switch {
		case errors.Is(err, botingress.ErrCustomInactive):
			customBotError(w, err)
		case errors.Is(err, billing.ErrEntitlementExceeded):
			writeV1Error(w, http.StatusConflict, "MANAGED_CHAT_LIMIT", "当前套餐的受管频道与群组数量已达上限", nil)
		case errors.Is(err, billing.ErrSubscriptionReadOnly):
			writeV1Error(w, http.StatusForbidden, "SUBSCRIPTION_READ_ONLY", "套餐宽限期已结束，现有接入仍保留", nil)
		case errors.As(err, &missing):
			username := customUsername
			if username == "" {
				_, username = s.bindingBot(r.Context())
			}
			writeV1Error(w, http.StatusPreconditionFailed, "BOT_RIGHTS_REQUIRED", "所选机器人缺少 Telegram 管理权限", map[string]string{
				"missing":   strings.Join(missing.rights, ","),
				"grant_url": telegramAdminGrantURL(username, missing.channel, missing.rights),
			})
		case errors.Is(err, tenantstore.ErrInvalidBindChallenge):
			writeV1Error(w, http.StatusBadRequest, "INVALID_BIND_CHALLENGE", err.Error(), nil)
		case errors.Is(err, tenantstore.ErrBindReceiptRequired):
			writeV1Error(w, http.StatusConflict, "BIND_RECEIPT_REQUIRED", err.Error(), nil)
		case errors.Is(err, tenantstore.ErrNotChatAdmin):
			writeV1Error(w, http.StatusForbidden, "CHAT_ADMIN_REQUIRED", err.Error(), nil)
		case errors.Is(err, tenantstore.ErrBotNotReady):
			writeV1Error(w, http.StatusPreconditionFailed, "BOT_NOT_READY", err.Error(), nil)
		case errors.Is(err, tenantstore.ErrChatAlreadyBound):
			writeV1Error(w, http.StatusConflict, "CHAT_ALREADY_BOUND", err.Error(), nil)
		case errors.Is(err, tenantstore.ErrInvalidBindChat):
			writeV1Error(w, http.StatusBadRequest, "INVALID_BIND_CHAT", err.Error(), nil)
		default:
			writeV1Error(w, http.StatusInternalServerError, "CHAT_BIND_FAILED", "绑定受管群组/频道失败", nil)
		}
		return
	}
	writeV1OK(w, http.StatusCreated, mc, "受管频道/群组绑定成功")
}

func (s *Server) bindingBot(ctx context.Context) (int64, string) {
	if s.deps.BindingBotIdentity != nil {
		return s.deps.BindingBotIdentity(ctx)
	}
	id, ok := tg.BotIDFromToken(s.botToken())
	bot := s.deps.BotClient
	if !ok || bot == nil || !bot.IsConnected() || bot.SelfID() != id {
		return 0, ""
	}
	return id, bot.SelfUsername()
}

func (s *Server) effectiveChatBindVerifier(botID int64) tenantstore.ChatBindVerifier {
	if s.deps.ChatBindVerifier != nil {
		return s.deps.ChatBindVerifier
	}
	if s.deps.DirectBotAPI != nil && botID > 0 {
		return directBotBindVerifier{api: s.deps.DirectBotAPI, token: s.botToken(), botID: botID}
	}
	return nil
}

type directBotBindVerifier struct {
	api   *tg.DirectBotAPI
	token string
	botID int64
}

type botRightsRequired struct {
	channel bool
	rights  []string
}

func (e *botRightsRequired) Error() string { return "main bot is missing required chat permissions" }

func (v directBotBindVerifier) botMembership(ctx context.Context, chatID int64) (*models.ChatMember, error) {
	member, err := v.api.GetChatMember(ctx, v.token, chatID, v.botID)
	var apiErr *tg.BotAPIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode == http.StatusBadRequest || apiErr.ErrorCode == http.StatusForbidden) {
		return nil, tenantstore.ErrBotNotReady
	}
	return member, err
}

func (v directBotBindVerifier) VerifyChat(ctx context.Context, chatID, telegramUserID int64) (tenantstore.VerifiedChat, error) {
	botMember, err := v.botMembership(ctx, chatID)
	if err != nil {
		return tenantstore.VerifiedChat{}, err
	}
	if !mapTelegramMemberStatus(botMember).IsAdmin() {
		return tenantstore.VerifiedChat{}, tenantstore.ErrBotNotReady
	}
	member, err := v.api.GetChatMember(ctx, v.token, chatID, telegramUserID)
	if err != nil {
		return tenantstore.VerifiedChat{}, err
	}
	if !mapTelegramMemberStatus(member).CanBindChat() {
		return tenantstore.VerifiedChat{}, tenantstore.ErrNotChatAdmin
	}
	chat, err := v.api.GetChat(ctx, v.token, chatID)
	if err != nil {
		return tenantstore.VerifiedChat{}, err
	}
	if chat.ID != chatID {
		return tenantstore.VerifiedChat{}, tenantstore.ErrInvalidBindChat
	}
	isChannel := chat.Type == models.ChatTypeChannel
	if missing := tg.MissingCommunityChatRights(botMember, isChannel); len(missing) > 0 {
		return tenantstore.VerifiedChat{}, &botRightsRequired{channel: isChannel, rights: missing}
	}
	creator := member != nil && member.Type == models.ChatMemberTypeOwner && member.Owner != nil &&
		member.Owner.User != nil && !member.Owner.User.IsBot && member.Owner.User.ID == telegramUserID
	return tenantstore.VerifiedChat{Type: tenant.ChatType(chat.Type), Title: chat.Title, Username: chat.Username, Creator: creator}, nil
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
