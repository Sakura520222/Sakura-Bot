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
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/embedder"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
)

type webBindVerifierFunc func(context.Context, int64, int64) (tenantstore.VerifiedChat, error)

const sqliteOperationAuditDDL = `CREATE TABLE audit_events (
	id INTEGER PRIMARY KEY, event_id TEXT NOT NULL UNIQUE, tenant_id TEXT, scope TEXT NOT NULL,
	actor_id TEXT NOT NULL, action TEXT NOT NULL, target_id TEXT, success BOOLEAN NOT NULL,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	CHECK ((scope='tenant' AND tenant_id IS NOT NULL) OR (scope='platform' AND tenant_id IS NULL))
)`

func (fn webBindVerifierFunc) VerifyChat(ctx context.Context, chatID, userID int64) (tenantstore.VerifiedChat, error) {
	return fn(ctx, chatID, userID)
}

func openP1WrapupServer(t *testing.T, extraEnv string, verifier tenantstore.ChatBindVerifier, onWebhook func(string, int64), setup ...func(*sql.DB)) *Server {
	t.Helper()
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = raw.Close() })

	for _, ddl := range []string{
		sqliteOperationAuditDDL,
		`CREATE TABLE platform_registration_policy (id INTEGER PRIMARY KEY, public_enabled BOOLEAN, revision INTEGER)`,
		`INSERT INTO platform_registration_policy VALUES (1, FALSE, 1)`,
		`CREATE TABLE tenants (
			id TEXT PRIMARY KEY, slug TEXT UNIQUE NOT NULL, name TEXT NOT NULL,
			status TEXT NOT NULL, default_locale TEXT NOT NULL, timezone TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE communities (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, slug TEXT NOT NULL,
			name TEXT NOT NULL, locale TEXT NOT NULL, telegram_admin_sync_policy TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(tenant_id, slug)
		)`,
		`CREATE TABLE managed_chats (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, community_id TEXT NOT NULL,
			telegram_chat_id INTEGER NOT NULL UNIQUE, chat_type TEXT NOT NULL,
			title TEXT NOT NULL, username TEXT NULL, enabled INTEGER NOT NULL,
			verified_at TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE chat_bind_challenges (
			challenge_hash BLOB PRIMARY KEY, tenant_id TEXT NOT NULL, community_id TEXT NOT NULL,
			actor_id TEXT NOT NULL, bot_id INTEGER NOT NULL, picker_id INTEGER NOT NULL,
			telegram_user_id INTEGER, telegram_chat_id INTEGER, is_channel BOOLEAN NOT NULL DEFAULT FALSE,
			managed_chat_id TEXT, expires_at TEXT NOT NULL, UNIQUE (bot_id, picker_id)
		)`,
		`CREATE TABLE private_archive_indexes (
			id TEXT PRIMARY KEY,tenant_id TEXT, community_id TEXT,managed_chat_id TEXT,active_marker INTEGER,
			model_id TEXT,dimension INTEGER,credential_id TEXT,cursor_revision INTEGER DEFAULT 0,cursor_message_id INTEGER DEFAULT 0,
			available_at INTEGER DEFAULT 0, lease_id TEXT DEFAULT '', failures INTEGER DEFAULT 0,
			UNIQUE(tenant_id,community_id,managed_chat_id,active_marker)
		)`,
		`CREATE TABLE private_channel_ai_settings (tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,version TEXT,
			summary_enabled BOOLEAN,assistant_enabled BOOLEAN,credential_id TEXT,model TEXT,PRIMARY KEY(tenant_id,community_id,managed_chat_id),
			FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE)`,
		`CREATE TABLE private_knowledge_archives (
			tenant_id TEXT NOT NULL, community_id TEXT NOT NULL, managed_chat_id TEXT NOT NULL,
			enabled BOOLEAN NOT NULL, enabled_since INTEGER NOT NULL, revision INTEGER NOT NULL,
			PRIMARY KEY (tenant_id, community_id, managed_chat_id)
		)`,
		`CREATE TABLE private_knowledge_sources (
			tenant_id TEXT NOT NULL, community_id TEXT NOT NULL, managed_chat_id TEXT NOT NULL,
			telegram_message_id INTEGER NOT NULL, telegram_pts INTEGER NOT NULL, revision INTEGER NOT NULL,
			published_at INTEGER NOT NULL, deleted BOOLEAN NOT NULL, content TEXT NOT NULL,
			PRIMARY KEY (tenant_id, community_id, managed_chat_id, telegram_message_id)
		)`,
		`CREATE TABLE platform_users (
			id TEXT PRIMARY KEY, username TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active', locale TEXT NOT NULL DEFAULT 'zh-CN',
			timezone TEXT NOT NULL DEFAULT 'UTC', is_platform_owner BOOLEAN NOT NULL DEFAULT FALSE,
			mfa_enabled BOOLEAN NOT NULL DEFAULT FALSE, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE user_identities (
			id TEXT PRIMARY KEY, user_id TEXT NOT NULL, provider TEXT NOT NULL,
			subject TEXT NOT NULL, secret_hash TEXT NOT NULL DEFAULT '', metadata TEXT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(provider, subject)
		)`,
		`CREATE TABLE auth_sessions (
			id TEXT PRIMARY KEY, user_id TEXT NOT NULL, tenant_id TEXT NOT NULL,
			access_hash TEXT NOT NULL UNIQUE, refresh_hash TEXT NOT NULL UNIQUE, csrf_token TEXT NOT NULL,
			client_ip TEXT NOT NULL DEFAULT '', user_agent TEXT NOT NULL DEFAULT '',
			access_until TEXT NOT NULL, refresh_until TEXT NOT NULL, revoked_at TEXT NULL, created_at TEXT NOT NULL
		)`,
		`CREATE TABLE tenant_members (
			tenant_id TEXT NOT NULL, user_id TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'member',
			status TEXT NOT NULL DEFAULT 'active', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, user_id)
		)`,
		`CREATE TABLE invite_codes (
			code TEXT PRIMARY KEY, created_by TEXT NULL, max_uses INTEGER NOT NULL DEFAULT 1,
			used_count INTEGER NOT NULL DEFAULT 0, expires_at TEXT NULL, disabled BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TEXT NOT NULL
		)`,
		`INSERT INTO tenants (id, slug, name, status, default_locale, timezone, created_at, updated_at)
		 VALUES ('00000000000070008000000000000001', 'default', 'Default', 'active', 'zh-CN', 'UTC', '2026-01-01 00:00:00', '2026-01-01 00:00:00')`,
		`INSERT INTO communities (id, tenant_id, slug, name, locale, telegram_admin_sync_policy, created_at, updated_at)
		 VALUES ('00000000000070008000000000000002', '00000000000070008000000000000001', 'default', 'Default', 'zh-CN', 'sync_moderator', '2026-01-01 00:00:00', '2026-01-01 00:00:00')`,
	} {
		if _, err := raw.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}

	prepareTeamSchema(t, raw)
	for _, configure := range setup {
		configure(raw)
	}
	platformDB := database.NewPlatformDB(raw)
	idSvc := identity.NewService(platformDB, database.DialectSQLite)
	tenantRepo := tenantstore.NewRepository(platformDB)
	onboarding := tenantstore.NewOnboardingService(tenantRepo)
	mainBot := mtproto.NewClient()
	mainBot.SetSelf(123456, "SakuraMainBot")
	mainBot.SetConnected(true)

	envText := "TELEGRAM_BOT_TOKEN=123456:test-token\nSESSION_SIGNING_KEY=test-signing-key\nTELEGRAM_WEBHOOK_SECRET=wh-secret-xyz\n" + extraEnv
	cfg := newTestConfigWithEnv(t, envText)
	wh := botapi.NewWebhookHandler(func(_ context.Context, accountID string) (string, bool, error) {
		if accountID == "main" {
			return "wh-secret-xyz", true, nil
		}
		return "", false, nil
	}, func(_ context.Context, accountID string, updateID int64, _ json.RawMessage) error {
		if onWebhook != nil {
			onWebhook(accountID, updateID)
		}
		return nil
	})

	archive := knowledgearchive.NewStore(platformDB.Scoped(), database.DialectSQLite)
	private, err := OpenArchiveIndex(cfg, platformDB, archive, embedder.NewGenerator(cfg.Env))
	if err != nil {
		t.Fatal(err)
	}
	return New(Deps{
		Config:           cfg,
		BotClient:        mainBot,
		Identity:         idSvc,
		TenantRepo:       tenantRepo,
		Onboarding:       onboarding,
		KnowledgeArchive: archive,
		PrivateKnowledge: private,
		ChatBindVerifier: verifier,
		WebhookHandler:   wh,
	})
}

func newTestConfigWithEnv(t *testing.T, envContent string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	envPath := dir + "/.env"
	jsonPath := dir + "/config.json"
	if err := os.WriteFile(envPath, []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jsonPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(envPath, jsonPath)
	if err := cfg.Init(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestP1InviteFlowMultiTenantAntiHijackAndRefresh(t *testing.T) {
	const channelID = -1001125107539
	const botID = 123456
	verifier := webBindVerifierFunc(func(_ context.Context, chatID, userID int64) (tenantstore.VerifiedChat, error) {
		if chatID != channelID || (userID != 777001 && userID != 888002) {
			t.Fatalf("verifier received a browser-supplied ID: chat=%d user=%d", chatID, userID)
		}
		return tenantstore.VerifiedChat{Type: tenant.ChatTypeChannel, Title: "Verified Channel"}, nil
	})
	srv := openP1WrapupServer(t, "WEBUI_SETUP_TOKEN="+testSetupToken+"\n", verifier, nil)

	// 1. 平台所有者初始化本地管理员并获得 Access + Refresh Cookie。
	setupBody := `{"username":"owner","display_name":"Owner","password":"OwnerStrong!2026","setup_token":"` + testSetupToken + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", bytes.NewBufferString(setupBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("setup 期望 201，got=%d body=%s", rec.Code, rec.Body.String())
	}
	ownerCookies := rec.Result().Cookies()

	// 2. 平台所有者创建内测邀请码。
	invReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/invites", bytes.NewBufferString(`{"code":"P1-BETA-01","max_uses":2,"ttl_hours":24}`))
	invReq.Header.Set("Content-Type", "application/json")
	for _, c := range ownerCookies {
		invReq.AddCookie(c)
	}
	invRec := httptest.NewRecorder()
	srv.ServeHTTP(invRec, invReq)
	if invRec.Code != http.StatusCreated {
		t.Fatalf("创建邀请码期望 201，got=%d body=%s", invRec.Code, invRec.Body.String())
	}

	// 3. 租户 A 使用邀请码注册独立租户。
	regAReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewBufferString(`{"invite_code":"P1-BETA-01","username":"tenanta","password":"TenantAStrong!2026","tenant_name":"Alpha Team"}`))
	regAReq.Header.Set("Content-Type", "application/json")
	regARec := httptest.NewRecorder()
	srv.ServeHTTP(regARec, regAReq)
	if regARec.Code != http.StatusCreated {
		t.Fatalf("租户 A 邀请注册期望 201，got=%d body=%s", regARec.Code, regARec.Body.String())
	}
	cookiesA := regARec.Result().Cookies()

	// 租户 A 禁止访问 /api/v1/admin/invites。
	forbidReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/invites", nil)
	for _, c := range cookiesA {
		forbidReq.AddCookie(c)
	}
	forbidRec := httptest.NewRecorder()
	srv.ServeHTTP(forbidRec, forbidReq)
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("普通租户访问 /api/v1/admin/invites 应返回 403，got=%d", forbidRec.Code)
	}

	// 4. 租户 A 轮换 Refresh Token，拿到全新 Cookie。
	refReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	for _, c := range cookiesA {
		refReq.AddCookie(c)
	}
	refRec := httptest.NewRecorder()
	srv.ServeHTTP(refRec, refReq)
	if refRec.Code != http.StatusOK {
		t.Fatalf("Refresh 期望 200，got=%d body=%s", refRec.Code, refRec.Body.String())
	}
	cookiesA = refRec.Result().Cookies()

	// 5. 租户 A 获取自己的社区并生成一次性绑定 Challenge + 绑定频道。
	commAReq := httptest.NewRequest(http.MethodGet, "/api/v1/communities", nil)
	for _, c := range cookiesA {
		commAReq.AddCookie(c)
	}
	commARec := httptest.NewRecorder()
	srv.ServeHTTP(commARec, commAReq)
	if commARec.Code != http.StatusOK {
		t.Fatalf("ListCommunities 期望 200，got=%d body=%s", commARec.Code, commARec.Body.String())
	}
	var commAResp struct {
		Data struct {
			Items []tenant.Community `json:"items"`
		} `json:"data"`
	}
	_ = json.Unmarshal(commARec.Body.Bytes(), &commAResp)
	if len(commAResp.Data.Items) != 1 {
		t.Fatalf("租户 A 应仅看到自己的 1 个社区，got=%d", len(commAResp.Data.Items))
	}
	commAID := commAResp.Data.Items[0].ID

	request := func(method, path, body string, cookies []*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	communityPath := func(id string) string { return "/api/v1/communities/" + id }
	create := func(id string, cookies []*http.Cookie) string {
		t.Helper()
		rec := request(http.MethodPost, communityPath(id)+"/bind-challenges", `{"bot_username":"spoofed_bot"}`, cookies)
		var result struct {
			Data tenantstore.BindChallenge `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != http.StatusCreated {
			t.Fatalf("create challenge: status=%d err=%v", rec.Code, err)
		}
		if result.Data.DeepLink != "https://t.me/"+srv.deps.BotClient.SelfUsername()+"?start=bind_"+result.Data.Token {
			t.Fatal("challenge URL must use the authenticated Bot account")
		}
		return result.Data.Token
	}
	verify := func(id, token string, cookies []*http.Cookie) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"token": token, "telegram_chat_id": -33, "telegram_user_id": 999, "title": "Forged",
		})
		return request(http.MethodPost, communityPath(id)+"/managed-chats/verify", string(body), cookies)
	}
	receive := func(token string, actor int64) {
		t.Helper()
		picker, err := srv.onboardingSvc.OpenPicker(t.Context(), botID, actor, token)
		if err != nil {
			t.Fatal(err)
		}
		if recorded, err := srv.onboardingSvc.RecordChatSelection(t.Context(), botID, actor, -picker.RequestID, channelID); err != nil || !recorded {
			t.Fatalf("receipt: recorded=%v err=%v", recorded, err)
		}
	}

	tokenA := create(commAID, cookiesA)
	if rec := verify(commAID, tokenA, cookiesA); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"BIND_RECEIPT_REQUIRED"`) {
		t.Fatalf("browser-supplied Telegram identity accepted: %d %s", rec.Code, rec.Body.String())
	}
	receive(tokenA, 777001)
	if rec := verify(commAID, tokenA, cookiesA); rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"Verified Channel"`) {
		t.Fatalf("invited tenant with Telegram receipt: %d %s", rec.Code, rec.Body.String())
	}
	for _, ep := range []string{"/api/channels", "/api/system/status"} {
		if rec := request(http.MethodGet, ep, "", cookiesA); rec.Code != http.StatusForbidden {
			t.Fatalf("legacy route %s must remain isolated: status=%d", ep, rec.Code)
		}
	}
	if rec := request(http.MethodGet, "/api/v1/auth/session", "", cookiesA); !strings.Contains(rec.Body.String(), `"legacy_admin_access":false`) {
		t.Fatalf("invited tenant was offered legacy access: %s", rec.Body.String())
	}

	regB := request(http.MethodPost, "/api/v1/auth/register",
		`{"invite_code":"P1-BETA-01","username":"tenantb","password":"TenantBStrong!2026","tenant_name":"Beta Team"}`, nil)
	if regB.Code != http.StatusCreated {
		t.Fatalf("register Tenant B: %d %s", regB.Code, regB.Body.String())
	}
	cookiesB := regB.Result().Cookies()
	list := request(http.MethodGet, "/api/v1/communities", "", cookiesB)
	var commBResp struct {
		Data struct {
			Items []tenant.Community `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &commBResp); err != nil || len(commBResp.Data.Items) != 1 {
		t.Fatalf("Tenant B community: %d %s", list.Code, list.Body.String())
	}
	commBID := commBResp.Data.Items[0].ID
	if rec := verify(commBID, tokenA, cookiesB); rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-tenant token accepted: %d %s", rec.Code, rec.Body.String())
	}
	tokenB := create(commBID, cookiesB)
	receive(tokenB, 888002)
	if rec := verify(commBID, tokenB, cookiesB); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"CHAT_ALREADY_BOUND"`) {
		t.Fatalf("same channel claimed by two tenants: %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodGet, communityPath(commBID)+"/managed-chats", "", cookiesB); !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("Tenant B can see another tenant's assets: %s", rec.Body.String())
	}
	ownerToken := create(tenant.DefaultCommunityID, ownerCookies)
	if rec := verify(tenant.DefaultCommunityID, ownerToken, ownerCookies); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"BIND_RECEIPT_REQUIRED"`) {
		t.Fatalf("deployment owner bypassed Telegram receipt: %d %s", rec.Code, rec.Body.String())
	}

	// 8. 平台所有者会话可以进入遗留管理接口（状态探针不因门禁被拒）。
	statusReq := httptest.NewRequest(http.MethodGet, "/api/system/status", nil)
	for _, c := range ownerCookies {
		statusReq.AddCookie(c)
	}
	statusRec := httptest.NewRecorder()
	srv.ServeHTTP(statusRec, statusReq)
	if statusRec.Code == http.StatusForbidden {
		t.Fatalf("平台所有者访问 /api/system/status 不应被权限门禁拒绝: %s", statusRec.Body.String())
	}
}

func TestP1WebhookAuthAndSaaSHostRestartBlocked(t *testing.T) {
	var gotAccount string
	var gotUpdateID int64
	srv := openP1WrapupServer(t, "SAKURA_DEPLOY_MODE=saas\n", nil, func(acc string, uid int64) {
		gotAccount = acc
		gotUpdateID = uid
	})

	// 1. Webhook 缺少或错误 Secret 必须返回 401。
	badWH := httptest.NewRequest(http.MethodPost, "/webhooks/telegram/bot/main", bytes.NewBufferString(`{"update_id":101}`))
	badWH.Header.Set(botapi.HeaderSecretToken, "wrong-secret")
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badWH)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("错误 Webhook Secret 必须返回 401，got=%d", badRec.Code)
	}

	// 2. 正确 Header Secret 返回 200 并触发异步入队回调。
	okWH := httptest.NewRequest(http.MethodPost, "/webhooks/telegram/bot/main", bytes.NewBufferString(`{"update_id":2026}`))
	okWH.Header.Set(botapi.HeaderSecretToken, "wh-secret-xyz")
	okRec := httptest.NewRecorder()
	srv.ServeHTTP(okRec, okWH)
	if okRec.Code != http.StatusOK || gotAccount != "main" || gotUpdateID != 2026 {
		t.Fatalf("合法 Webhook 校验失败: status=%d account=%q update=%d", okRec.Code, gotAccount, gotUpdateID)
	}

	// 3. SaaS 模式下宿主机重启接口必须返回 403 Forbidden（RFC §3.2 / §15.1）。
	//    托管实例上不存在「先到先得」的本地管理员引导：/api/v1/auth/setup 对全网开放，
	//    而它创建的是平台超级管理员，因此必须整体禁用；平台所有者改用管理 Token 登录。
	setupReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", bytes.NewBufferString(`{"username":"attacker","password":"AttackerStrong!2026"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupRec := httptest.NewRecorder()
	srv.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusForbidden || len(setupRec.Result().Cookies()) != 0 {
		t.Fatalf("SaaS 模式下 /api/v1/auth/setup 必须返回 403 且不得签发任何会话 Cookie，got=%d body=%s", setupRec.Code, setupRec.Body.String())
	}
	sessionRec := httptest.NewRecorder()
	srv.ServeHTTP(sessionRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/session", nil))
	if strings.Contains(sessionRec.Body.String(), `"needs_local_setup":true`) {
		t.Fatalf("SaaS 模式不得提示首次初始化本地管理员: %s", sessionRec.Body.String())
	}
	hasLocalAdmin, err := srv.identitySvc.HasLocalAdmin(context.Background())
	if err != nil {
		t.Fatalf("查询本地管理员失败: %v", err)
	}
	if hasLocalAdmin {
		t.Fatalf("被拒的 setup 请求不得创建任何本地管理员账户")
	}
	cookies := saasOwnerCookies(t, srv, "123456:test-token")

	restartReq := httptest.NewRequest(http.MethodPost, "/api/system/restart", nil)
	for _, c := range cookies {
		restartReq.AddCookie(c)
	}
	restartRec := httptest.NewRecorder()
	srv.ServeHTTP(restartRec, restartReq)
	if restartRec.Code != http.StatusForbidden {
		t.Fatalf("SaaS 模式下 /api/system/restart 必须返回 403，got=%d body=%s", restartRec.Code, restartRec.Body.String())
	}

	// 4. SaaS 模式下裸表在线编辑接口（已从租户工作台下线的 DatabaseView 后端）同样必须拒绝，即使请求者是平台所有者。
	for _, ep := range []string{"/api/tables", "/api/tables/summaries", "/api/tables/summaries/rows"} {
		rawReq := httptest.NewRequest(http.MethodGet, ep, nil)
		for _, c := range cookies {
			rawReq.AddCookie(c)
		}
		rawRec := httptest.NewRecorder()
		srv.ServeHTTP(rawRec, rawReq)
		if rawRec.Code != http.StatusForbidden {
			t.Fatalf("SaaS 模式下裸库接口 %s 必须返回 403，got=%d body=%s", ep, rawRec.Code, rawRec.Body.String())
		}
	}
}

// saasOwnerCookies 在禁用本地管理员引导的 SaaS 模式下，以平台所有者的管理 Token 登录换取会话 Cookie。
func saasOwnerCookies(t *testing.T, srv *Server, botToken string) []*http.Cookie {
	t.Helper()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		bytes.NewBufferString(`{"token":"`+ComputeAdminToken(botToken)+`"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("平台所有者管理 Token 登录失败: code=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	return loginRec.Result().Cookies()
}
