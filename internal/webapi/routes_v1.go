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
	"crypto/subtle"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelidentity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/version"
)

// V1Response 定义 RFC §3.1 统一 REST API 响应契约：
// 标准 HTTP 状态码 + {code, message, params, data, request_id}。
type V1Response struct {
	Code      string            `json:"code"`
	Message   string            `json:"message,omitempty"`
	Params    map[string]string `json:"params,omitempty"`
	Data      any               `json:"data,omitempty"`
	RequestID string            `json:"request_id"`
}

func writeV1OK(w http.ResponseWriter, status int, data any, message string) {
	if status == 0 {
		status = http.StatusOK
	}
	writeJSON(w, status, V1Response{
		Code:      "OK",
		Message:   message,
		Data:      data,
		RequestID: responseRequestID(w),
	})
}

func writeV1Error(w http.ResponseWriter, status int, code, message string, params map[string]string) {
	writeJSON(w, status, V1Response{
		Code:      code,
		Message:   message,
		Params:    params,
		RequestID: responseRequestID(w),
	})
}

func responseRequestID(w http.ResponseWriter) string {
	if id := w.Header().Get(requestIDHeader); id != "" {
		return id
	}
	id := logging.NewTraceID()
	w.Header().Set(requestIDHeader, id)
	return id
}

func (s *Server) registerV1Routes(mux *http.ServeMux) {
	s.registerWikiSpaceRoutes(mux)
	s.registerOperationAudit(mux)
	// 健康探针（RFC §15.3：区分 liveness 与 readiness）
	mux.HandleFunc("GET /api/health/live", s.handleHealthLive)
	mux.HandleFunc("GET /api/health/ready", s.handleHealthReady)

	// 统一双栈身份认证（/api/v1/auth/*）
	mux.HandleFunc("GET /api/v1/auth/session", s.handleV1AuthSession)
	mux.HandleFunc("POST /api/v1/auth/setup", s.handleV1AuthSetup)
	mux.HandleFunc("POST /api/v1/auth/login", s.handleV1AuthLogin)
	mux.HandleFunc("POST /api/v1/auth/telegram/start", s.startConsoleOIDC)
	mux.HandleFunc("POST /api/v1/auth/telegram/link", s.startConsoleOIDC)
	mux.HandleFunc("POST /api/v1/auth/refresh", s.handleV1AuthRefresh)
	mux.HandleFunc("POST /api/v1/auth/register", s.handleV1AuthRegister)
	mux.HandleFunc("POST /api/v1/auth/logout", s.handleV1AuthLogout)
	mux.HandleFunc("POST /api/v1/auth/logout-all", s.handleV1AuthLogoutAll)

	// 租户上下文、Bot-First 防抢注社区接入与平台运维物理分域接口（/api/v1/*）
	mux.HandleFunc("GET /api/v1/tenants/current", s.handleV1CurrentTenant)
	mux.HandleFunc("GET /api/v1/analytics", s.handleV1Analytics)
	mux.HandleFunc("GET /api/v1/communities", s.handleV1ListCommunities)
	mux.HandleFunc("GET /api/v1/communities/{community_id}/managed-chats", s.handleV1ListManagedChats)
	mux.HandleFunc("POST /api/v1/communities/{community_id}/bind-challenges", s.handleV1CreateBindChallenge)
	mux.HandleFunc("POST /api/v1/communities/{community_id}/managed-chats/verify", s.handleV1VerifyAndBindChat)
	mux.HandleFunc("POST /api/v1/communities/{community_id}/managed-chats/takeovers", s.handleV1RequestChatTakeover)
	mux.HandleFunc("GET /api/v1/communities/{community_id}/managed-chats/takeovers", s.handleV1ListChatTakeovers)
	mux.HandleFunc("GET /api/v1/communities/{community_id}/managed-chats/{asset_id}/permissions", s.handleV1ManagedChatPermissions)
	mux.HandleFunc("DELETE /api/v1/communities/{community_id}/managed-chats/{asset_id}", s.handleV1RemoveManagedChat)
	s.registerV1KnowledgeRoutes(mux)
	s.registerChannelIndexEnrollment(mux)
	s.registerManagedGuard(mux)
	s.registerDistribution(mux)
	s.registerPublications(mux)
	s.registerCommunitySubmissions(mux)
	s.registerBreakGlass(mux)
	s.registerAssistantGrants(mux)
	s.registerLifecycle(mux)
	mux.HandleFunc("GET /api/v1/admin/telegram/main-transport", s.handleMainTransportStatus)
	mux.HandleFunc("GET /api/v1/admin/telegram/webhooks/{account_id}", s.handleWebhookQueue)
	mux.HandleFunc("POST /api/v1/admin/telegram/webhooks/{account_id}/{update_id}/retry", s.handleWebhookRetry)
	mux.HandleFunc("GET "+hostedUserBotSettingsPath, s.handleHostedUserBotSettings)
	mux.HandleFunc("PUT "+hostedUserBotSettingsPath, s.handleHostedUserBotSettings)
	s.registerTeamRoutes(mux)
	s.registerBusinessRoles(mux)
	s.registerWorkflowRoutes(mux)
	s.registerAgentRoutes(mux)
	s.registerIntegrationRoutes(mux)
	s.registerMedia(mux)
	s.registerCustomBotRoutes(mux)
	s.registerHostedUserBots(mux)
	s.registerEdge(mux)
	mux.HandleFunc("GET /api/v1/admin/channel-mappings", s.handleChannelMappings)
	mux.HandleFunc("GET /api/v1/admin/channel-mappings/assets", s.handleChannelMappings)
	mux.HandleFunc("PUT /api/v1/admin/channel-mappings/{id}", s.handleChannelMappings)
	mux.HandleFunc("GET /api/v1/admin/operations", s.handleOperations)
	mux.HandleFunc("GET "+deploymentSettingsPath, s.handleDeploymentSettings)
	mux.HandleFunc("PUT "+deploymentSettingsPath, s.handleDeploymentSettings)
	mux.HandleFunc("POST "+deploymentSettingsPath+"/apply", s.handleDeploymentSettings)
	mux.HandleFunc("GET /api/v1/admin/overview", s.handleV1AdminOverview)
	mux.HandleFunc("GET /api/v1/admin/registration", s.handleRegistrationPolicy)
	mux.HandleFunc("PUT /api/v1/admin/registration", s.handleRegistrationPolicy)
	mux.HandleFunc("GET /api/v1/admin/invites", s.handleV1AdminListInvites)
	mux.HandleFunc("POST /api/v1/admin/invites", s.handleV1AdminCreateInvite)
	mux.HandleFunc("DELETE /api/v1/admin/invites/{code}", s.handleV1AdminDisableInvite)

	// 3.0 统一 Telegram Bot API Webhook 安全入站（Header X-Telegram-Bot-Api-Secret-Token 恒定时间校验）
	mux.HandleFunc("POST /webhooks/telegram/bot/{account_id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("account_id") == "assistant" && s.deps.HostedAssistant != nil && s.deps.HostedAssistant.Handler != nil {
			s.deps.HostedAssistant.Handler.ServeHTTP(w, r)
			return
		}
		if s.deps.CustomBots != nil && strings.HasPrefix(r.PathValue("account_id"), "custom-") {
			s.deps.CustomBots.ServeHTTP(w, r)
			return
		}
		if s.webhookHandler == nil {
			http.NotFound(w, r)
			return
		}
		s.webhookHandler.ServeHTTP(w, r)
	})

	// P2 商业化闭环：套餐、账务与用量、BYOK 加密凭据、统一支付 Webhook
	s.registerV1BillingRoutes(mux)
}

func (s *Server) handleHealthLive(w http.ResponseWriter, _ *http.Request) {
	writeV1OK(w, http.StatusOK, map[string]any{
		"status":   "alive",
		"revision": version.BuildRevision(),
		"version":  version.Version,
	}, "")
}

func (s *Server) handleHealthReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	checks := map[string]string{"service": "ok"}
	type result struct{ name, status string }
	results := make(chan result, 3)
	pending := 0
	probe := func(name string, timeout time.Duration, check func(context.Context) string) {
		pending++
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		var once sync.Once
		report := func(status string) { once.Do(func() { results <- result{name, status} }) }
		// Bound the response even if a driver still has a socket timeout pending.
		stop := context.AfterFunc(ctx, func() { report("unreachable") })
		go func() {
			defer cancel()
			status := check(ctx)
			stop()
			if ctx.Err() != nil {
				status = "unreachable"
			}
			report(status)
		}()
	}
	if s.deps.DB != nil && s.deps.DB.DB != nil {
		probe("mysql", 3*time.Second, func(ctx context.Context) string {
			return dependencyReadiness(s.deps.DB.DB.PingContext(ctx))
		})
	} else if s.deps.ControlPlane || s.deployMode() == deployModeSaaS {
		checks["mysql"] = "missing"
	}
	if s.deps.Cache.Client() != nil {
		probe("redis", 2*time.Second, func(ctx context.Context) string {
			return dependencyReadiness(s.deps.Cache.Ping(ctx))
		})
	} else if cfg := s.deps.Config; cfg != nil && cfg.Env != nil && strings.TrimSpace(cfg.Env.Get("REDIS_URL")) != "" {
		checks["redis"] = "missing"
	}
	probe("qdrant", 2*time.Second, s.vectorReadiness)
	for range pending {
		r := <-results
		if r.status != "" {
			checks[r.name] = r.status
		}
	}
	for _, status := range checks {
		if status != "ok" {
			writeV1Error(w, http.StatusServiceUnavailable, "SERVICE_NOT_READY", "核心依赖尚未就绪", checks)
			return
		}
	}
	writeV1OK(w, http.StatusOK, map[string]any{
		"status": "ready",
		"checks": checks,
	}, "")
}

func dependencyReadiness(err error) string {
	if err != nil {
		return "unreachable"
	}
	return "ok"
}

// resolveRequestAuth 按优先级解析当前请求身份：
//  1. DB 会话 HttpOnly Cookie（Argon2id 登录签发，可随时吊销）
//  2. 无状态签名 HttpOnly Cookie（过渡期 Token 登录签发）
//  3. Authorization: Bearer <jwt>（及受控迁移期 ?token=）
func (s *Server) resolveRequestAuth(r *http.Request, now time.Time) (WebUIUser, tenant.Context, bool, bool) {
	// 1 & 2. 检查 HttpOnly 会话 Cookie。
	if rawCookie := extractSessionCookie(r); rawCookie != "" {
		if s.identitySvc != nil {
			if p, err := s.identitySvc.VerifyAccessSession(r.Context(), rawCookie); err == nil && s.consoleOwnerAuthorized(r, p) {
				u := WebUIUser{
					UserID:          p.UserID,
					Username:        p.Username,
					DisplayName:     p.DisplayName,
					IsPlatformOwner: p.IsPlatformOwner,
					Roles:           p.Roles,
					CSRFToken:       p.CSRFToken,
					sessionID:       p.SessionID,
				}
				tc := tenant.Context{
					TenantID:    p.TenantID,
					CommunityID: tenant.DefaultCommunityID,
					ActorID:     p.UserID,
					Roles:       p.Roles,
					Locale:      p.Locale,
				}
				if tc.HasRole(tenant.RoleCommunityMember) {
					tc.CommunityID = ""
					grants, err := s.identitySvc.CommunityGrants(tenant.WithContext(r.Context(), tc))
					if err != nil {
						return WebUIUser{}, tenant.Context{}, false, false
					}
					tc.CommunityRoles = grants
					for cid := range grants {
						if tc.CommunityID == "" || cid < tc.CommunityID {
							tc.CommunityID = cid
						}
					}
				} else if tc.TenantID != tenant.DefaultTenantID {
					tc.CommunityID = ""
					if s.tenantRepo != nil {
						tc.CommunityID, _ = s.tenantRepo.DefaultCommunityID(tenant.WithContext(r.Context(), tc))
					}
				}
				return u, tc, true, true
			}
		}
		if !s.legacyAdminSessionsEnabled() {
			return WebUIUser{}, tenant.Context{}, false, false
		}
		if u, err := VerifyAccessToken(rawCookie, s.sessionSigningKey(), s.devMode(), now); err == nil {
			return s.legacyRequestAuth(u, true)
		}
	}

	// 3. Bearer / 受控 Query Token。
	if !s.legacyAdminSessionsEnabled() {
		return WebUIUser{}, tenant.Context{}, false, false
	}
	rawTok := s.extractBearerToken(r)
	if rawTok != "" {
		if u, err := VerifyAccessToken(rawTok, s.sessionSigningKey(), s.devMode(), now); err == nil {
			return s.legacyRequestAuth(u, false)
		}
		// 兼容旧签发使用 botToken 而已新增 SESSION_SIGNING_KEY 的平滑窗口。
		if s.sessionSigningKey() != s.botToken() && s.botToken() != "" {
			if u, err := VerifyAccessToken(rawTok, s.botToken(), s.devMode(), now); err == nil {
				return s.legacyRequestAuth(u, false)
			}
		}
	}
	return WebUIUser{}, tenant.Context{}, false, false
}

func (s *Server) extractBearerToken(r *http.Request) string {
	if r == nil {
		return ""
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(auth, "Bearer ") || strings.HasPrefix(auth, "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if s.allowLegacyQueryToken() {
		if q := strings.TrimSpace(r.URL.Query().Get("token")); q != "" {
			return q
		}
	}
	return ""
}

func (s *Server) isLegacyPlatformOwner(u WebUIUser) bool {
	if u.IsDev {
		return s.devMode()
	}
	if u.UserID == tenant.LegacyAdminActorID {
		return true
	}
	id, err := strconv.ParseInt(u.UserID, 10, 64)
	return err == nil && s.isConsoleTelegramOwner(id)
}

func (s *Server) legacyRequestAuth(u WebUIUser, viaCookie bool) (WebUIUser, tenant.Context, bool, bool) {
	if !s.isLegacyPlatformOwner(u) {
		return u, tenant.Context{}, false, viaCookie
	}
	u.IsPlatformOwner = true
	return u, tenant.DefaultSelfHostedContext(u.UserID, "zh-CN"), true, viaCookie
}

func (s *Server) handleV1AuthSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	now := time.Now().UTC()
	hasLocalAdmin := false
	localAuthReady := false
	selfHosted := !s.deps.ControlPlane && s.deployMode() != deployModeSaaS
	if s.identitySvc != nil {
		if exists, err := s.identitySvc.HasLocalAdmin(r.Context()); err == nil {
			localAuthReady = true
			hasLocalAdmin = exists
		}
	}
	u, tc, ok, _ := s.resolveRequestAuth(r, now)
	data := map[string]any{
		"authenticated":         ok,
		"can_refresh":           !ok && extractRefreshCookie(r) != "",
		"https":                 s.isRequestHTTPS(r),
		"deploy_mode":           s.deployMode(),
		"telegram_oidc_ready":   s.consoleOIDCReady(r),
		"dev_mode":              s.devMode(),
		"local_auth_ready":      localAuthReady,
		"needs_local_setup":     selfHosted && localAuthReady && !hasLocalAdmin,
		"local_setup_available": selfHosted && localAuthReady && !hasLocalAdmin && s.localSetupToken() != "",
		"legacy_token_auth":     s.legacyAdminSessionsEnabled() && s.botToken() != "",
	}
	if !ok && !selfHosted && s.identitySvc != nil {
		if p, err := s.identitySvc.RegistrationPolicy(r.Context()); err == nil {
			data["public_registration"] = p.Public
		}
	}
	if ok {
		data["user_id"] = u.UserID
		data["username"] = u.Username
		data["display_name"] = u.DisplayName
		data["tenant_id"] = tc.TenantID
		data["community_id"] = tc.CommunityID
		data["roles"] = tc.Roles
		data["is_platform_owner"] = u.IsPlatformOwner
		data["business_roles_available"] = s.deps.BusinessRoles != nil && u.CSRFToken != ""
		data["wiki_spaces_available"] = s.deps.WikiSpaces != nil && u.CSRFToken != ""
		data["legacy_admin_access"] = s.canAccessLegacyAdminAPI(u, tc)
		data["original_wiki_admin_access"] = s.canManageOriginalWiki(u, tc)
		data["can_confirm_channel_mappings"] = s.deps.DB != nil && s.deps.DB.DB != nil && channelidentity.CanConfirm(tc)
		data["csrf_token"] = u.CSRFToken
		if s.deps.BreakGlass != nil && u.CSRFToken != "" && extractSessionCookie(r) != "" {
			data["break_glass_available"] = true
			data["break_glass_operator"], _ = s.deps.BreakGlass.Operator(r.Context(), supportActor(r, u, tc))
		}
		if s.deps.TenantLifecycle != nil {
			data["tenant_lifecycle_available"] = true
			frozen, _ := s.deps.TenantLifecycle.Frozen(r.Context(), tc.TenantID)
			data["tenant_closing"] = frozen
		}
		if s.consoleOIDCReady(r) && u.CSRFToken != "" {
			data["telegram_link_available"], _ = s.identitySvc.CanLinkTelegram(r.Context(), u.UserID)
		}
	}
	writeV1OK(w, http.StatusOK, data, "")
}

func (s *Server) localSetupToken() string {
	if s.deps.Config == nil || s.deps.Config.Env == nil {
		return ""
	}
	// The operator provisions this separately from the Bot and account passwords.
	token := strings.TrimSpace(s.deps.Config.Env.Get("WEBUI_SETUP_TOKEN"))
	if len(token) < 32 {
		return ""
	}
	return token
}

func (s *Server) handleV1AuthSetup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.ControlPlane || s.deployMode() == deployModeSaaS {
		writeV1Error(w, http.StatusForbidden, "LOCAL_SETUP_DISABLED", "SaaS 托管模式已禁用本地管理员自助初始化", nil)
		return
	}
	token := s.localSetupToken()
	if token == "" {
		writeV1Error(w, http.StatusForbidden, "LOCAL_SETUP_NOT_CONFIGURED", "请通过服务器配置授权首次管理员初始化", nil)
		return
	}
	if !s.allowIP(w, r, s.authLoginRL, "auth", "初始化尝试过于频繁，请稍后重试", time.Now().UTC()) {
		return
	}
	if s.identitySvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "AUTH_DB_UNAVAILABLE", "身份数据库服务尚未就绪", nil)
		return
	}
	var body struct {
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
		SetupToken  string `json:"setup_token"`
	}
	if err := readJSONBody(r, &body, 32*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的请求格式", nil)
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.SetupToken), []byte(token)) != 1 {
		writeV1Error(w, http.StatusForbidden, "SETUP_TOKEN_INVALID", "初始化口令无效", nil)
		return
	}
	if _, err := s.identitySvc.SetupLocalAdmin(r.Context(), body.Username, body.DisplayName, body.Password); err != nil {
		switch {
		case errors.Is(err, identity.ErrAlreadyInitialized):
			writeV1Error(w, http.StatusConflict, "ALREADY_INITIALIZED", err.Error(), nil)
		case errors.Is(err, identity.ErrInvalidUsername), errors.Is(err, identity.ErrWeakPassword):
			writeV1Error(w, http.StatusBadRequest, "INVALID_INPUT", err.Error(), nil)
		default:
			writeV1Error(w, http.StatusInternalServerError, "SETUP_FAILED", "初始化管理员账户失败", nil)
		}
		return
	}

	sess, err := s.identitySvc.LoginWithPassword(s.sessionAuditContext(r, "auth.setup"), body.Username, body.Password, s.realClientIP(r), r.UserAgent())
	if err != nil {
		writeV1Error(w, http.StatusInternalServerError, "SESSION_ISSUE_FAILED", "管理员已创建但签发会话失败，请直接登录", nil)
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
	}, "本地管理员初始化成功")
}

func (s *Server) handleV1AuthLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.allowIP(w, r, s.authLoginRL, "auth", "登录尝试过于频繁，请稍后重试", time.Now().UTC()) {
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Token    string `json:"token"`
	}
	if err := readJSONBody(r, &body, 32*1024); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的登录请求", nil)
		return
	}

	// 路径 A：本地 Argon2id 用户名 + 密码登录。
	if strings.TrimSpace(body.Username) != "" {
		if s.identitySvc == nil {
			writeV1Error(w, http.StatusServiceUnavailable, "AUTH_DB_UNAVAILABLE", "身份数据库服务尚未就绪", nil)
			return
		}
		sess, err := s.identitySvc.LoginWithPassword(s.sessionAuditContext(r, "auth.login"), body.Username, body.Password, s.realClientIP(r), r.UserAgent())
		if err != nil {
			if errors.Is(err, identity.ErrNoTenantMembership) {
				writeV1Error(w, http.StatusForbidden, "NO_TENANT_MEMBERSHIP", err.Error(), nil)
				return
			}
			if !errors.Is(err, identity.ErrInvalidCredentials) {
				writeV1Error(w, http.StatusServiceUnavailable, "AUTH_STORE_UNAVAILABLE", "会话存储暂时不可用，请稍后重试", nil)
				return
			}
			s.recordDeniedPasswordLogin(r)
			writeV1Error(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "用户名或密码错误", nil)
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
		}, "登录成功")
		return
	}

	// 路径 B：迁移期管理 Token / 开发模式登录（同样写入 HttpOnly 会话 Cookie）。
	if !s.legacyAdminSessionsEnabled() {
		writeV1Error(w, http.StatusForbidden, "LEGACY_AUTH_DISABLED", "请使用平台账号或 Telegram 登录", nil)
		return
	}
	inputTok := strings.TrimSpace(body.Token)
	if inputTok == "" {
		writeV1Error(w, http.StatusBadRequest, "MISSING_CREDENTIALS", "请输入用户名和密码，或管理 Token", nil)
		return
	}
	now := time.Now().UTC()
	signingKey := s.sessionSigningKey()
	if s.devMode() && inputTok == "dev" {
		jwtStr, err := CreateAccessToken("dev", signingKey, now)
		if err != nil {
			writeV1Error(w, http.StatusInternalServerError, "TOKEN_ISSUE_FAILED", "签发会话失败", nil)
			return
		}
		s.setSessionCookie(w, r, jwtStr, jwtTTLSeconds)
		writeV1OK(w, http.StatusOK, map[string]any{
			"user_id":           "dev",
			"tenant_id":         tenant.DefaultTenantID,
			"roles":             []string{tenant.RolePlatformOwner, tenant.RoleTenantOwner},
			"is_platform_owner": true,
		}, "开发模式登录成功")
		return
	}

	expectedAdmin := ComputeAdminToken(s.botToken())
	if expectedAdmin != "" && subtle.ConstantTimeCompare([]byte(inputTok), []byte(expectedAdmin)) == 1 {
		jwtStr, err := CreateAccessToken("admin", signingKey, now)
		if err != nil {
			writeV1Error(w, http.StatusInternalServerError, "TOKEN_ISSUE_FAILED", "签发会话失败", nil)
			return
		}
		s.setSessionCookie(w, r, jwtStr, jwtTTLSeconds)
		writeV1OK(w, http.StatusOK, map[string]any{
			"user_id":           "admin",
			"tenant_id":         tenant.DefaultTenantID,
			"roles":             []string{tenant.RolePlatformOwner, tenant.RoleTenantOwner},
			"is_platform_owner": true,
		}, "登录成功")
		return
	}

	writeV1Error(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "管理 Token 错误", nil)
}

func (s *Server) handleV1AuthLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	access, refresh := extractSessionCookie(r), extractRefreshCookie(r)
	if s.identitySvc != nil && (access != "" || refresh != "") {
		if err := s.identitySvc.RevokePresentedSessions(s.sessionAuditContext(r, "auth.logout"), access, refresh); err != nil {
			writeSessionRevokeError(w)
			return
		}
	}
	s.clearSessionCookies(w, r)
	writeV1OK(w, http.StatusOK, map[string]any{"logged_out": true}, "已安全退出")
}

func writeSessionRevokeError(w http.ResponseWriter) {
	writeV1Error(w, http.StatusServiceUnavailable, "SESSION_REVOKE_FAILED", "暂时无法撤销登录会话，请重试", nil)
}

func (s *Server) handleV1CurrentTenant(w http.ResponseWriter, r *http.Request) {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "缺少有效租户上下文", nil)
		return
	}
	u, _ := UserFromContext(r.Context())
	writeV1OK(w, http.StatusOK, map[string]any{
		"tenant_id":         tc.TenantID,
		"community_id":      tc.CommunityID,
		"actor_id":          tc.ActorID,
		"roles":             tc.Roles,
		"is_platform_owner": u.IsPlatformOwner,
		"deploy_mode":       s.deployMode(),
	}, "")
}

func (s *Server) handleV1AdminOverview(w http.ResponseWriter, r *http.Request) {
	u, ok := UserFromContext(r.Context())
	if !ok || !u.IsPlatformOwner {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "仅平台运维管理员可访问 /admin 接口", nil)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]any{
		"version":        version.Version,
		"deploy_mode":    s.deployMode(),
		"uptime_seconds": time.Since(s.startedAt).Seconds(),
		"bot_connected":  s.deps.BotClient != nil && s.deps.BotClient.IsConnected(),
		"db_configured":  s.deps.DB != nil && s.deps.DB.DB != nil,
		"https":          s.isRequestHTTPS(r),
	}, "")
}
