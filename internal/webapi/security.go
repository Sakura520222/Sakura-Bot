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
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	// HTTPS 强制使用 __Host- 前缀 Cookie（RFC §2.5），自部署纯 HTTP 环境安全降级。
	cookieNameHTTPS    = "__Host-sakura_session"
	cookieNameHTTP     = "sakura_session"
	cookieRefreshHTTPS = "__Host-sakura_refresh"
	cookieRefreshHTTP  = "sakura_refresh"

	deployModeSelfHosted = "self_hosted"
	deployModeSaaS       = "saas"
)

// TrustedProxySet 解析并匹配 TRUSTED_PROXIES（逗号分隔 IP 或 CIDR），防客户端伪造 X-Forwarded-For。
type TrustedProxySet struct {
	prefixes []netip.Prefix
}

// ParseTrustedProxies 解析 TRUSTED_PROXIES 配置；无效项安全忽略。
func ParseTrustedProxies(raw string) *TrustedProxySet {
	set := &TrustedProxySet{}
	for _, item := range strings.Split(raw, ",") {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			if p, err := netip.ParsePrefix(s); err == nil {
				set.prefixes = append(set.prefixes, p)
			}
			continue
		}
		if addr, err := netip.ParseAddr(s); err == nil {
			addr = addr.Unmap()
			set.prefixes = append(set.prefixes, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}
	return set
}

// Contains 判断给定 IP 是否命中可信反代列表。
func (t *TrustedProxySet) Contains(ipStr string) bool {
	if t == nil || len(t.prefixes) == 0 {
		return false
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range t.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// RealClientIP resolves the nearest untrusted hop in the chain supplied by a
// configured proxy. A Cloudflare client header requires an observed edge hop.
func (t *TrustedProxySet) RealClientIP(r *http.Request) string {
	sockIP := clientSocketIP(r)
	if r == nil || !t.Contains(sockIP) {
		return sockIP
	}
	if cloudflareOriginProxies.Contains(sockIP) {
		return cloudflareClientIP(r, sockIP)
	}
	xff := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(xff) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(xff[i]))
		if err != nil || addr.Zone() != "" {
			return sockIP
		}
		hop := addr.Unmap().String()
		if cloudflareOriginProxies.Contains(hop) {
			return cloudflareClientIP(r, hop)
		}
		if !t.Contains(hop) {
			return hop
		}
	}
	return sockIP
}

// parseAllowedOrigins 解析显式允许的 CORS Origin 白名单（严格精确匹配，绝不反射任意 Origin）。
func parseAllowedOrigins(raw string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, item := range strings.Split(raw, ",") {
		o := strings.TrimRight(strings.TrimSpace(item), "/")
		if o != "" && o != "*" {
			out[o] = struct{}{}
		}
	}
	return out
}

func (s *Server) deployMode() string {
	if s.deps.Config != nil && s.deps.Config.Env != nil {
		if m := strings.ToLower(strings.TrimSpace(s.deps.Config.Env.Get("SAKURA_DEPLOY_MODE"))); m == deployModeSaaS {
			return deployModeSaaS
		}
	}
	return deployModeSelfHosted
}

// legacyAdminSessionsEnabled controls the migration fallback, independently
// of an authenticated default-tenant operator's access to the original APIs.
func (s *Server) legacyAdminSessionsEnabled() bool {
	if s.deps.ControlPlane {
		return false
	}
	if s.deployMode() != deployModeSaaS {
		return true
	}
	env := s.deps.Config.Env
	if _, configured := env.Lookup(config.KeyLegacyAdminAuth); !configured {
		return true
	}
	return env.GetBoolDef(config.KeyLegacyAdminAuth, false)
}

func (s *Server) allowLegacyQueryToken() bool {
	if !s.legacyAdminSessionsEnabled() {
		return false
	}
	if s.deps.Config != nil && s.deps.Config.Env != nil {
		if _, set := s.deps.Config.Env.Lookup(config.KeyAllowLegacyQueryToken); set {
			return s.deps.Config.Env.GetBoolDef(config.KeyAllowLegacyQueryToken, false)
		}
	}
	// SaaS 模式默认禁止 ?token= URL Query 认证；自部署迁移期默认兼容。
	return s.deployMode() != deployModeSaaS
}

func (s *Server) sessionSigningKey() string {
	if s.deps.Config != nil && s.deps.Config.Env != nil {
		if k := strings.TrimSpace(s.deps.Config.Env.Get("SESSION_SIGNING_KEY")); k != "" {
			return k
		}
	}
	return s.botToken()
}

func (s *Server) realClientIP(r *http.Request) string {
	if s.trustedProxies != nil {
		return s.trustedProxies.RealClientIP(r)
	}
	return clientSocketIP(r)
}

func (s *Server) isOriginAllowed(origin string) bool {
	if origin == "" || len(s.allowedOrigins) == 0 {
		return false
	}
	_, ok := s.allowedOrigins[strings.TrimRight(strings.TrimSpace(origin), "/")]
	return ok
}

func (s *Server) isRequestHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	// SaaS requires the immediate proxy to be explicitly trusted. Preserve
	// the legacy private reverse-proxy setup for self-hosted installations.
	proto := r.Header.Values("X-Forwarded-Proto")
	if len(proto) != 1 || !strings.EqualFold(strings.TrimSpace(proto[0]), "https") {
		return false
	}
	sockIP := clientSocketIP(r)
	return s.trustedProxies.Contains(sockIP) || s.deployMode() == deployModeSelfHosted && isPrivateOrLoopbackIP(sockIP)
}

// canAccessLegacyAdminAPI 判断当前会话能否访问 2.x 遗留的单租户管理接口（非 /api/v1/）。
// 遗留接口只操作默认租户的数据且无逐接口 RBAC，因此必须是默认租户内的所有者/管理员；
// 迁移期管理 Token 与开发模式身份本身即部署所有者。
func (s *Server) canAccessLegacyAdminAPI(u WebUIUser, tc tenant.Context) bool {
	if s.deps.ControlPlane {
		return false
	}
	if u.IsDev || u.UserID == "admin" {
		// 平台所有者仍需在其会话所绑定的默认租户内操作，避免带着其他租户的会话进入遗留接口。
		return tc.TenantID == tenant.DefaultTenantID
	}
	if tc.TenantID != tenant.DefaultTenantID {
		return false
	}
	return tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin)
}

// Original Wiki administration is a separate capability from the legacy WebUI.
// A platform owner who switched to another tenant must switch back first.
func (s *Server) canManageOriginalWiki(u WebUIUser, tc tenant.Context) bool {
	if s.deps.Wiki == nil || tc.TenantID != tenant.DefaultTenantID || !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
		return false
	}
	id, _ := strconv.ParseInt(u.UserID, 10, 64)
	return u.IsPlatformOwner || u.IsDev || u.UserID == "admin" || (id > 0 && s.deps.Config != nil && s.deps.Config.IsAdmin(id))
}

// isPlatformOperationRequest 判断请求是否属于平台运维后台能力（宿主机进程/日志/清库与裸表编辑）。
// 只读的运行状态探针除外，它由工作台总览展示给默认租户管理者。
func (s *Server) isPlatformOperationRequest(r *http.Request) bool {
	path := r.URL.Path
	if isLegacyDatabaseTablePath(path) || path == "/api/commands" || strings.HasPrefix(path, "/api/commands/") {
		return true
	}
	return strings.HasPrefix(path, "/api/system/") && path != "/api/system/status"
}

func isLegacyDatabaseTablePath(path string) bool {
	return path == "/api/tables" || strings.HasPrefix(path, "/api/tables/")
}

// isPlatformOperator 判断当前会话是否为平台所有者或平台运维角色。
func (s *Server) isPlatformOperator(u WebUIUser, tc tenant.Context) bool {
	return u.IsDev || u.IsPlatformOwner || tc.HasRole(tenant.RolePlatformOwner, tenant.RolePlatformOps)
}

func isPrivateOrLoopbackIP(ipStr string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate()
}

// isSameOriginRequest 校验状态修改请求的 Origin / Sec-Fetch-Site，防止跨站 CSRF。
func (s *Server) isSameOriginRequest(r *http.Request) bool {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" {
		if sfs == "cross-site" {
			return s.isOriginAllowed(r.Header.Get("Origin"))
		}
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	if s.isOriginAllowed(origin) {
		return true
	}
	scheme := "http"
	if s.isRequestHTTPS(r) {
		scheme = "https"
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != scheme || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	destination, err := url.Parse(scheme + "://" + strings.TrimSpace(r.Host))
	if err != nil || destination.Hostname() == "" || destination.User != nil || destination.Path != "" || destination.RawQuery != "" || destination.ForceQuery || destination.Fragment != "" {
		return false
	}
	return strings.EqualFold(u.Hostname(), destination.Hostname()) && originPort(u) == originPort(destination)
}

func originPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAgeSeconds int) {
	isHTTPS := s.isRequestHTTPS(r)
	name := cookieNameHTTP
	if isHTTPS {
		name = cookieNameHTTPS
	}
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAgeSeconds,
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) setRefreshCookie(w http.ResponseWriter, r *http.Request, value string, maxAgeSeconds int) {
	if strings.TrimSpace(value) == "" {
		return
	}
	isHTTPS := s.isRequestHTTPS(r)
	name := cookieRefreshHTTP
	if isHTTPS {
		name = cookieRefreshHTTPS
	}
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAgeSeconds,
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearSessionCookies(w http.ResponseWriter, r *http.Request) {
	isHTTPS := s.isRequestHTTPS(r)
	for _, name := range []string{cookieNameHTTP, cookieRefreshHTTP} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			Expires:  time.Unix(0, 0),
			HttpOnly: true,
			Secure:   false,
			SameSite: http.SameSiteLaxMode,
		})
	}
	if isHTTPS {
		for _, name := range []string{cookieNameHTTPS, cookieRefreshHTTPS} {
			http.SetCookie(w, &http.Cookie{
				Name:     name,
				Value:    "",
				Path:     "/",
				MaxAge:   -1,
				Expires:  time.Unix(0, 0),
				HttpOnly: true,
				Secure:   true,
				SameSite: http.SameSiteLaxMode,
			})
		}
	}
}

func extractSessionCookie(r *http.Request) string {
	if r == nil {
		return ""
	}
	if c, err := r.Cookie(cookieNameHTTPS); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value)
	}
	if c, err := r.Cookie(cookieNameHTTP); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value)
	}
	return ""
}

func extractRefreshCookie(r *http.Request) string {
	if r == nil {
		return ""
	}
	if c, err := r.Cookie(cookieRefreshHTTPS); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value)
	}
	if c, err := r.Cookie(cookieRefreshHTTP); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value)
	}
	return ""
}

func (s *Server) internalServiceSecret() string {
	if s.deps.Config != nil {
		if sec := s.deps.Config.InternalServiceSecret(); sec != "" {
			return sec
		}
		if s.deps.ControlPlane {
			return ""
		}
		return s.deps.Config.QABotToken()
	}
	return ""
}

func isStateChangingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}
