// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

func TestConsoleOIDCVerifiedProfileIssuesScopedCookies(t *testing.T) {
	s := openP1WrapupServer(t, "SAKURA_DEPLOY_MODE=saas\n", nil, nil)
	cfg := wiki.LoginConfig{Origin: "https://console.example.test"}
	tg := wiki.TelegramIdentity{TelegramID: 2345, Subject: []byte("verified-2345"), DisplayName: "Tenant Owner"}
	r := httptest.NewRequest(http.MethodGet, cfg.Origin+"/api/wiki/account/callback", nil)
	login := func(invite string) (*httptest.ResponseRecorder, string) {
		w := httptest.NewRecorder()
		var reason string
		s.finishConsoleOIDC(w, r, cfg, wiki.ConsoleLoginIntent{InviteCode: invite}, tg, func(msg string) { reason = msg })
		return w, reason
	}
	if w, reason := login(""); reason != "invite" || len(w.Result().Cookies()) != 0 {
		t.Fatalf("uninvited login %q %v", reason, w.Header())
	}
	if _, err := s.identitySvc.CreateInviteCode(t.Context(), "", "TENANT-OIDC", 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	w, reason := login("TENANT-OIDC")
	if reason != "" || w.Code != http.StatusSeeOther || w.Header().Get("Location") != cfg.Origin+"/login" {
		t.Fatalf("login %q %d %v", reason, w.Code, w.Header())
	}
	req := httptest.NewRequest(http.MethodGet, cfg.Origin+"/api/v1/auth/session", nil)
	cookies := w.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatal("expected short-lived access cookie and rotating refresh cookie")
	}
	for _, c := range cookies {
		if !strings.HasPrefix(c.Name, "__Host-") || c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
			t.Fatalf("unsafe session cookie: %s", c.Name)
		}
		req.AddCookie(c)
	}
	u, tc, ok, _ := s.resolveRequestAuth(req, time.Now())
	if !ok || tc.TenantID == tenant.DefaultTenantID || tc.CommunityID == "" || tc.CommunityID == tenant.DefaultCommunityID || !tc.HasRole(tenant.RoleTenantOwner) || u.IsPlatformOwner {
		t.Fatalf("wrong principal %v %v %v", ok, u.UserID, tc.TenantID)
	}
}

func TestConsoleOIDCStartsOnlyOnConfiguredOrigin(t *testing.T) {
	s := New(Deps{Config: webTestConfig(t), Identity: setupTestIdentityService(t), WikiAccounts: wiki.NewAccountService(nil), Logger: webTestLogger()})
	for _, test := range []struct {
		url, origin string
		status      int
	}{
		{"http://wiki.example.test", "http://wiki.example.test", http.StatusServiceUnavailable},
		{"https://elsewhere.example.test", "https://elsewhere.example.test", http.StatusServiceUnavailable},
		{"https://wiki.example.test", "https://other.example.test", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, test.url+"/api/v1/auth/telegram/start", strings.NewReader("{}"))
		req.Header.Set("Origin", test.origin)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != test.status || len(w.Result().Cookies()) != 0 {
			t.Fatalf("%s -> status %d want %d", test.url, w.Code, test.status)
		}
	}
}
