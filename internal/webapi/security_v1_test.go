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
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func setupTestIdentityService(t *testing.T) *identity.Service {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	for _, ddl := range []string{
		`CREATE TABLE tenants (id TEXT PRIMARY KEY, status TEXT NOT NULL)`,
		`CREATE TABLE platform_users (
			id TEXT PRIMARY KEY, username TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL,
			status TEXT NOT NULL, locale TEXT NOT NULL, timezone TEXT NOT NULL,
			is_platform_owner INTEGER NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE user_identities (
			id TEXT PRIMARY KEY, user_id TEXT NOT NULL, provider TEXT NOT NULL,
			subject TEXT NOT NULL, secret_hash TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(provider, subject)
		)`,
		`CREATE TABLE auth_sessions (
			id TEXT PRIMARY KEY, user_id TEXT NOT NULL, tenant_id TEXT NOT NULL,
			access_hash TEXT NOT NULL UNIQUE, refresh_hash TEXT NOT NULL UNIQUE,
			csrf_token TEXT NOT NULL, client_ip TEXT NOT NULL, user_agent TEXT NOT NULL,
			access_until TEXT NOT NULL, refresh_until TEXT NOT NULL, revoked_at TEXT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE tenant_members (
			tenant_id TEXT NOT NULL, user_id TEXT NOT NULL, role TEXT NOT NULL,
			status TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, user_id)
		)`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO tenants(id,status) VALUES(?,'active')", tenant.DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	return identity.NewService(database.NewPlatformDB(db), database.DialectSQLite)
}

func TestStrictCORSBlocksArbitraryOriginReflection(t *testing.T) {
	t.Setenv("ALLOWED_ORIGINS", "https://console.sakura.test")
	server := New(Deps{Config: webTestConfig(t), Logger: webTestLogger()})

	// 1. 第三方恶意 Origin 绝不可被反射，预检返回 403 且无 ACAO 头。
	evilPreflight := httptest.NewRequest(http.MethodOptions, "/api/dashboard", nil)
	evilPreflight.Header.Set("Origin", "https://evil.attacker.test")
	w := httptest.NewRecorder()
	server.ServeHTTP(w, evilPreflight)
	if w.Code != http.StatusForbidden || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("恶意 Origin 预检应被拦截且无 ACAO: code=%d headers=%v", w.Code, w.Header())
	}

	evilGet := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	evilGet.Header.Set("Origin", "https://evil.attacker.test")
	w = httptest.NewRecorder()
	server.ServeHTTP(w, evilGet)
	if w.Header().Get("Access-Control-Allow-Origin") != "" || w.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("恶意 Origin 不应获得任何 CORS 响应头: %v", w.Header())
	}

	// 2. 显式 ALLOWED_ORIGINS 白名单允许放行。
	okReq := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	okReq.Header.Set("Origin", "https://console.sakura.test")
	w = httptest.NewRecorder()
	server.ServeHTTP(w, okReq)
	if w.Header().Get("Access-Control-Allow-Origin") != "https://console.sakura.test" {
		t.Fatalf("白名单 Origin 应放行: %v", w.Header())
	}
}

func TestAuthRejectedResponsesCarrySecurityHeadersAndAllowedCORS(t *testing.T) {
	t.Setenv("ALLOWED_ORIGINS", "https://console.sakura.test")
	server := New(Deps{Config: webTestConfig(t), Logger: webTestLogger()})

	// 安全响应头与 CORS 白名单位于认证中间件之外：未登录的 401 与旧版接口同样携带基线响应头，
	// 否则跨域部署的前端读不到 401，无法触发续期或跳转登录。
	for _, tc := range []struct {
		name   string
		origin string
		wantAC string
	}{
		{name: "白名单 Origin", origin: "https://console.sakura.test", wantAC: "https://console.sakura.test"},
		{name: "非白名单 Origin", origin: "https://evil.attacker.test", wantAC: ""},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/current", nil)
		req.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: 未登录访问受保护接口应返回 401，实际 %d %s", tc.name, w.Code, w.Body.String())
		}
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != tc.wantAC {
			t.Fatalf("%s: 401 响应的 ACAO 应为 %q，实际 %q", tc.name, tc.wantAC, got)
		}
		for _, header := range []string{"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy"} {
			if w.Header().Get(header) == "" {
				t.Fatalf("%s: 401 响应缺少安全响应头 %s: %v", tc.name, header, w.Header())
			}
		}
	}
}

// TestRefreshWithUnavailableStoreKeepsCookies 确认「会话存储暂时不可用」不会被误判为「刷新令牌无效」：
// 前端在收到 401 时会先续期，若存储抖动也返回 401 并清除 Cookie，一次数据库抖动就会把所有在线用户清出登录态。
func TestRefreshWithUnavailableStoreKeepsCookies(t *testing.T) {
	const envText = "TELEGRAM_BOT_TOKEN=123456:test-token\nSESSION_SIGNING_KEY=test-signing-key\n"
	refresh := func(srv *Server) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
		req.AddCookie(&http.Cookie{Name: cookieRefreshHTTP, Value: "some-refresh-token"})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	cleared := func(rec *httptest.ResponseRecorder) int {
		n := 0
		for _, c := range rec.Result().Cookies() {
			if c.MaxAge < 0 {
				n++
			}
		}
		return n
	}

	// 1. 存储故障：返回 503，且不清除任何客户端 Cookie。
	closed, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	unavailable := refresh(New(Deps{
		Config:   newTestConfigWithEnv(t, envText),
		Identity: identity.NewService(database.NewPlatformDB(closed), database.DialectSQLite),
		Logger:   webTestLogger(),
	}))
	if unavailable.Code != http.StatusServiceUnavailable || cleared(unavailable) != 0 {
		t.Fatalf("会话存储不可用时应返回 503 且保留客户端 Cookie: code=%d cleared=%d body=%s",
			unavailable.Code, cleared(unavailable), unavailable.Body.String())
	}

	// 2. 存储正常但没有有效刷新令牌：才是真正的 401，并清除残留 Cookie。
	invalid := refresh(New(Deps{
		Config:   newTestConfigWithEnv(t, envText),
		Identity: setupTestIdentityService(t),
		Logger:   webTestLogger(),
	}))
	if invalid.Code != http.StatusUnauthorized || cleared(invalid) == 0 {
		t.Fatalf("刷新令牌无效时应返回 401 并清除 Cookie: code=%d cleared=%d body=%s",
			invalid.Code, cleared(invalid), invalid.Body.String())
	}
}

func TestTrustedProxiesRealClientIP(t *testing.T) {
	tp := ParseTrustedProxies("127.0.0.1/32,172.16.0.0/12")

	// 1. 不可信公网直连伪造 XFF -> 必须忽略伪造头。
	spoofed := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	spoofed.RemoteAddr = "203.0.113.50:54321"
	spoofed.Header.Set("X-Forwarded-For", "1.1.1.1")
	if got := tp.RealClientIP(spoofed); got != "203.0.113.50" {
		t.Fatalf("不可信来源应忽略 XFF，期望 203.0.113.50，实际 %q", got)
	}

	// 2. 可信反代转发多级 XFF -> 按右向左取首个非可信 IP（防止客户端前置注入）。
	proxied := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	proxied.RemoteAddr = "172.18.0.1:44444"
	proxied.Header.Set("X-Forwarded-For", "8.8.8.8, 198.51.100.22, 127.0.0.1")
	if got := tp.RealClientIP(proxied); got != "198.51.100.22" {
		t.Fatalf("可信反代应取右向左首个客户端 IP，期望 198.51.100.22，实际 %q", got)
	}
}

const testSetupToken = "test-setup-token-for-authorized-owner"

func TestV1DualStackCookieAuthCSRFAndAdminGuard(t *testing.T) {
	t.Setenv("WEBUI_SETUP_TOKEN", testSetupToken)
	idSvc := setupTestIdentityService(t)
	server := New(Deps{
		Config:   webTestConfig(t),
		Identity: idSvc,
		Logger:   webTestLogger(),
	})

	// 1. 首次查询 /api/v1/auth/session 报告 needs_local_setup=true。
	w := webTestResponse(t, server, http.MethodGet, "/api/v1/auth/session", "", "", http.StatusOK)
	if !strings.Contains(w.Body.String(), `"needs_local_setup":true`) {
		t.Fatalf("首次会话应提示需要初始化本地管理员: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"local_setup_available":true`) {
		t.Fatal("configured setup should be advertised to this self-hosted console")
	}
	if !strings.Contains(w.Body.String(), `"can_refresh":false`) {
		t.Fatal("a fresh login should not attempt session refresh")
	}
	refreshProbe := httptest.NewRequest(http.MethodGet, "/api/v1/auth/session", nil)
	refreshProbe.AddCookie(&http.Cookie{Name: cookieRefreshHTTP, Value: "fixture-refresh-cookie"})
	probe := httptest.NewRecorder()
	server.ServeHTTP(probe, refreshProbe)
	if probe.Code != http.StatusOK || !strings.Contains(probe.Body.String(), `"can_refresh":true`) || !strings.Contains(probe.Body.String(), `"authenticated":false`) {
		t.Fatal("the probe should only advertise refresh and should not authenticate the request")
	}

	ownerFields := `{"username":"owner","display_name":"Owner","password":"StrongPassword!2026"`
	for _, body := range []string{ownerFields + "}", ownerFields + `,"setup_token":"incorrect"}`} {
		refused := webTestResponse(t, server, http.MethodPost, "/api/v1/auth/setup", body, "", http.StatusForbidden)
		if len(refused.Result().Cookies()) != 0 {
			t.Fatal("unauthorized setup issued a session")
		}
	}
	if initialized, err := idSvc.HasLocalAdmin(t.Context()); err != nil || initialized {
		t.Fatal("an invalid setup request changed administrator state", err)
	}

	// 2. 首次初始化本地 Argon2id 管理员，在 HTTPS 反代下自动下发 __Host- Secure Cookie。
	setupReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(ownerFields+`,"setup_token":"`+testSetupToken+`"}`))
	setupReq.RemoteAddr = "127.0.0.1:12345"
	setupReq.Header.Set("X-Forwarded-Proto", "https")
	setupReq.Header.Set("Content-Type", "application/json")
	sw := httptest.NewRecorder()
	server.ServeHTTP(sw, setupReq)
	if sw.Code != http.StatusCreated {
		t.Fatalf("初始化失败: %d %s", sw.Code, sw.Body.String())
	}
	cookies := sw.Result().Cookies()
	if len(cookies) != 2 ||
		cookies[0].Name != cookieNameHTTPS || !cookies[0].HttpOnly || !cookies[0].Secure ||
		cookies[1].Name != cookieRefreshHTTPS || !cookies[1].HttpOnly || !cookies[1].Secure {
		t.Fatalf("HTTPS 下应同时下发 __Host- session 与 refresh HttpOnly Secure Cookie: %+v", cookies)
	}
	sessCookie := cookies[0]

	// 3. 携带 HttpOnly Cookie 访问 /api/v1/tenants/current 与 /api/v1/admin/overview 成功。
	for _, ep := range []string{"/api/v1/tenants/current", "/api/v1/admin/overview"} {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		req.AddCookie(sessCookie)
		rw := httptest.NewRecorder()
		server.ServeHTTP(rw, req)
		if rw.Code != http.StatusOK {
			t.Fatalf("Cookie 访问 %s 应返回 200，实际 %d %s", ep, rw.Code, rw.Body.String())
		}
	}

	// 4. 跨站伪造 Origin + Cookie 发起写操作 -> 必须触发 CSRF 403 拦截！
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/channels", strings.NewReader(`{"channel_url":"@demo"}`))
	csrfReq.Host = "sakura.example.com"
	csrfReq.Header.Set("Origin", "https://evil.example.com")
	csrfReq.AddCookie(sessCookie)
	cw := httptest.NewRecorder()
	server.ServeHTTP(cw, csrfReq)
	if cw.Code != http.StatusForbidden {
		t.Fatalf("跨站 Cookie 写操作应被 CSRF 拦截，实际 %d %s", cw.Code, cw.Body.String())
	}

	// 5. 非平台所有者访问 /api/v1/admin/overview 返回 403。
	nonAdminJWT, _ := CreateAccessToken("999999", mainTestToken, server.startedAt)
	webTestResponse(t, server, http.MethodGet, "/api/v1/admin/overview", "", nonAdminJWT, http.StatusForbidden)

	// 6. 登出吊销服务端会话后，原 Cookie 立刻失效（401）。
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq.AddCookie(sessCookie)
	lw := httptest.NewRecorder()
	server.ServeHTTP(lw, logoutReq)
	if lw.Code != http.StatusOK {
		t.Fatalf("登出失败: %d", lw.Code)
	}
	afterReq := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/current", nil)
	afterReq.AddCookie(sessCookie)
	aw := httptest.NewRecorder()
	server.ServeHTTP(aw, afterReq)
	if aw.Code != http.StatusUnauthorized {
		t.Fatalf("吊销会话后原 Cookie 应返回 401，实际 %d", aw.Code)
	}

	// 7. 自部署纯 HTTP 探针与登录降级为 sakura_session（Secure=false）。
	httpLogin := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"owner","password":"StrongPassword!2026"}`))
	httpLogin.RemoteAddr = "192.168.1.5:55555"
	hw := httptest.NewRecorder()
	server.ServeHTTP(hw, httpLogin)
	if hw.Code != http.StatusOK {
		t.Fatalf("HTTP 密码登录失败: %d %s", hw.Code, hw.Body.String())
	}
	httpCookies := hw.Result().Cookies()
	if len(httpCookies) != 2 ||
		httpCookies[0].Name != cookieNameHTTP || httpCookies[0].Secure || !httpCookies[0].HttpOnly ||
		httpCookies[1].Name != cookieRefreshHTTP || httpCookies[1].Secure || !httpCookies[1].HttpOnly {
		t.Fatalf("纯 HTTP 自部署应降级为 sakura_session 与 sakura_refresh (Secure=false, HttpOnly=true): %+v", httpCookies)
	}

	// 8. liveness & readiness 探针返回标准 v1 契约。
	for _, ep := range []string{"/api/health/live", "/api/health/ready"} {
		pw := webTestResponse(t, server, http.MethodGet, ep, "", "", http.StatusOK)
		var resp V1Response
		if err := json.Unmarshal(pw.Body.Bytes(), &resp); err != nil || resp.Code != "OK" || resp.RequestID == "" {
			t.Fatalf("健康探针 %s 契约不符: %s", ep, pw.Body.String())
		}
	}
}
