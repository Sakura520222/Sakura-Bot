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
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
		sqliteOperationAuditDDL,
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
	const edge = "173.245.48.10"
	const directEdge = "173.245.48.11:443"
	const caddy = "172.18.0.1:44444"
	tp := ParseTrustedProxies("127.0.0.1/32,172.16.0.0/12,173.245.48.11/32")
	for _, tc := range []struct {
		name, remote, want string
		xff, cf            []string
	}{
		{
			name: "untrusted direct connection", remote: "203.0.113.50:54321", want: "203.0.113.50",
			xff: []string{edge}, cf: []string{"198.51.100.33"},
		},
		{
			name: "ordinary Caddy ignores Cloudflare header", remote: caddy, want: "198.51.100.22",
			xff: []string{edge, "198.51.100.22, 127.0.0.1"}, cf: []string{"198.51.100.33"},
		},
		{
			name: "only Cloudflare header behind Caddy", remote: caddy, want: "172.18.0.1",
			cf: []string{"198.51.100.33"},
		},
		{
			name: "Cloudflare edge behind Caddy", remote: caddy, want: "198.51.100.22",
			xff: []string{"203.0.113.5, 198.51.100.22", edge + ", 127.0.0.1"}, cf: []string{"198.51.100.22"},
		},
		{
			name: "IPv6 Cloudflare edge behind Caddy", remote: caddy, want: "2001:db8::22",
			xff: []string{"2606:4700::10"}, cf: []string{"2001:db8::22"},
		},
		{
			name: "approved direct Cloudflare socket", remote: directEdge, want: "2001:db8::22",
			cf: []string{"2001:db8::22"},
		},
		{
			name: "Cloudflare socket still requires trusted proxy", remote: edge + ":443", want: edge,
			cf: []string{"198.51.100.33"},
		},
		{
			name: "multiple Cloudflare IP headers", remote: caddy, want: edge,
			xff: []string{edge}, cf: []string{"198.51.100.22", "198.51.100.33"},
		},
		{
			name: "invalid Cloudflare IP", remote: caddy, want: edge,
			xff: []string{edge}, cf: []string{"not-an-ip"},
		},
		{
			name: "malformed forwarded boundary", remote: caddy, want: "172.18.0.1",
			xff: []string{edge + ", invalid, 127.0.0.1"}, cf: []string{"198.51.100.33"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/health", nil)
			r.RemoteAddr = tc.remote
			for _, value := range tc.xff {
				r.Header.Add("X-Forwarded-For", value)
			}
			for _, value := range tc.cf {
				r.Header.Add("CF-Connecting-IP", value)
			}
			if got := tp.RealClientIP(r); got != tc.want {
				t.Fatalf("client IP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestForwardedHTTPSRequiresTrustedProxyInSaaS(t *testing.T) {
	newServer := func(settings string) *Server {
		return New(Deps{Config: newTestConfigWithEnv(t, settings), Logger: webTestLogger()})
	}
	const proxy = "192.168.32.1:30123"
	trusted := newServer("SAKURA_DEPLOY_MODE=saas\nTRUSTED_PROXIES=192.168.32.1/32\n")
	untrusted := newServer("SAKURA_DEPLOY_MODE=saas\nTRUSTED_PROXIES=\n")
	selfHosted := newServer("SAKURA_DEPLOY_MODE=self_hosted\nTRUSTED_PROXIES=\n")
	for _, tc := range []struct {
		name   string
		server *Server
		proto  []string
		want   bool
	}{
		{"SaaS untrusted private peer", untrusted, []string{"https"}, false},
		{"SaaS trusted proxy", trusted, []string{"https"}, true},
		{"duplicate forwarded protocol fields", trusted, []string{"https", "https"}, false},
		{"comma-separated forwarded protocols", trusted, []string{"https, http"}, false},
		{"self-hosted private peer", selfHosted, []string{"https"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://console.example.test/api/v1/auth/session", nil)
			r.RemoteAddr = proxy
			for _, value := range tc.proto {
				r.Header.Add("X-Forwarded-Proto", value)
			}
			if got := tc.server.isRequestHTTPS(r); got != tc.want {
				t.Fatalf("HTTPS = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestSameOriginFallbackMatchesSchemeHostAndEffectivePort(t *testing.T) {
	const allowlisted = "https://operator.example.test:9443"
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTRUSTED_PROXIES=192.168.32.1/32\nALLOWED_ORIGINS="+allowlisted+"\n")
	server := New(Deps{Config: cfg, Logger: webTestLogger()})
	for _, tc := range []struct {
		name, host, proto, origin string
		want                      bool
	}{
		{"trusted HTTPS proxy", "console.example.test", "https", "https://console.example.test", true},
		{"explicit default HTTPS origin port", "console.example.test", "https", "https://console.example.test:443", true},
		{"explicit default HTTPS request port", "console.example.test:443", "https", "https://console.example.test", true},
		{"explicit default HTTP port", "console.example.test", "http", "http://console.example.test:80", true},
		{"same non-default port", "console.example.test:8443", "https", "https://console.example.test:8443", true},
		{"same host but different scheme", "console.example.test", "https", "http://console.example.test", false},
		{"same scheme and host but different port", "console.example.test:8443", "https", "https://console.example.test", false},
		{"same scheme and port but different host", "console.example.test:8443", "https", "https://elsewhere.example.test:8443", false},
		{"explicitly allowed origin", "console.example.test", "https", allowlisted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/api/v1/auth/logout", nil)
			r.RemoteAddr = "192.168.32.1:30123"
			r.Header.Set("X-Forwarded-Proto", tc.proto)
			r.Header.Set("Origin", tc.origin)
			if tc.origin == allowlisted {
				r.Header.Set("Sec-Fetch-Site", "cross-site")
			}
			if got := server.isSameOriginRequest(r); got != tc.want {
				t.Fatalf("same-origin check = %t, want %t", got, tc.want)
			}
		})
	}
}

type oneLoginPerProxyClient map[string]int

func (g oneLoginPerProxyClient) Allow(_ context.Context, group, client string, _ int, _ time.Duration) (bool, error) {
	key := group + "/" + client
	g[key]++
	return g[key] == 1, nil
}

func TestLoginRateGateUsesAuthoritativeProxyClient(t *testing.T) {
	gate := oneLoginPerProxyClient{}
	srv := New(Deps{Config: newTestConfigWithEnv(t, "TRUSTED_PROXIES=127.0.0.1/32\n"), RateGate: gate, Logger: webTestLogger()})
	for _, tc := range []struct {
		xff, cf string
		want    int
	}{
		{"198.51.100.22", "203.0.113.31", http.StatusBadRequest},
		{"198.51.100.22", "203.0.113.32", http.StatusTooManyRequests},
		{"198.51.100.33", "203.0.113.31", http.StatusBadRequest},
		{"173.245.48.4", "203.0.113.43", http.StatusBadRequest},
		{"173.245.48.4", "203.0.113.44", http.StatusBadRequest},
		{"173.245.48.4", "203.0.113.43", http.StatusTooManyRequests},
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader("{"))
		r.RemoteAddr = "127.0.0.1:8443"
		r.Header.Set("X-Forwarded-For", tc.xff)
		r.Header.Set("CF-Connecting-IP", tc.cf)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("login from %s returned %d, want %d", tc.xff, w.Code, tc.want)
		}
	}
	if len(gate) != 4 || gate["auth/198.51.100.22"] != 2 || gate["auth/198.51.100.33"] != 1 ||
		gate["auth/203.0.113.43"] != 2 || gate["auth/203.0.113.44"] != 1 {
		t.Fatalf("login requests used incorrect buckets: %v", gate)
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
