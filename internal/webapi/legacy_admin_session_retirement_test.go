// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/guard"
)

func TestInPlaceSaaSRetiresLegacyAdminSessions(t *testing.T) {
	const origin = "https://console.example.test"
	const ownerName = "retirement-owner"
	const ownerPassword = "Fixture-retirement-2026!"
	const sharedEnv = "SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\n" +
		"TELEGRAM_BOT_TOKEN=" + mainTestToken + "\nSESSION_SIGNING_KEY=fixture-retirement-signing-key\n" +
		"ALLOW_LEGACY_QUERY_TOKEN=true\nPLATFORM_OWNER_TELEGRAM_IDS=42\n"
	const guardConfig = "/api/guard/config"
	ids := setupTestIdentityService(t)
	owner, err := ids.SetupLocalAdmin(t.Context(), ownerName, "Retirement owner", ownerPassword)
	if err != nil {
		t.Fatal(err)
	}
	var widgetReplays int
	newServer := func(legacy string) *Server {
		cfg := newTestConfigWithEnv(t, sharedEnv+"SAKURA_LEGACY_ADMIN_AUTH="+legacy+"\n")
		logger := webTestLogger()
		return New(Deps{
			Config: cfg, Identity: ids, Guard: guard.NewService(nil, cfg, nil, nil, logger), Logger: logger,
			ConsumeLegacyLoginReplay: func(context.Context, string, time.Time) (bool, error) {
				widgetReplays++
				return true, nil
			},
		})
	}
	call := func(t *testing.T, srv *Server, method, path, body, bearer string, cookies []*http.Cookie, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		r.Header.Set("Origin", origin)
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d", method, r.URL.Path, w.Code, status)
		}
		return w
	}
	derivedLogin := `{"token":"` + ComputeAdminToken(mainTestToken) + `"}`
	passwordLogin := `{"username":"` + ownerName + `","password":"` + ownerPassword + `"}`
	widgetDate := strconv.FormatInt(time.Now().Unix(), 10)
	widgetSecret := sha256.Sum256([]byte(mainTestToken))
	mac := hmac.New(sha256.New, widgetSecret[:])
	_, _ = mac.Write([]byte("auth_date=" + widgetDate + "\nid=42"))
	widgetBody := `{"id":"42","auth_date":"` + widgetDate + `","hash":"` + hex.EncodeToString(mac.Sum(nil)) + `"}`

	before := newServer("true")
	legacyLogin := call(t, before, http.MethodPost, "/api/v1/auth/login", derivedLogin, "", nil, http.StatusOK)
	legacyCookies := legacyLogin.Result().Cookies()
	if len(legacyCookies) != 1 || legacyCookies[0].Name != cookieNameHTTPS {
		t.Fatal("legacy login did not issue the expected session cookie")
	}
	call(t, before, http.MethodGet, guardConfig, "", "", legacyCookies, http.StatusOK)
	widget := call(t, before, http.MethodPost, "/api/auth/telegram-callback", widgetBody, "", nil, http.StatusOK)
	var signed struct {
		Token string `json:"access_token"`
	}
	if err := json.Unmarshal(widget.Body.Bytes(), &signed); err != nil || signed.Token == "" || widgetReplays != 1 {
		t.Fatal("legacy widget did not issue a signed test session", err)
	}
	queryPath := guardConfig + "?token=" + url.QueryEscape(signed.Token)
	call(t, before, http.MethodGet, guardConfig, "", signed.Token, nil, http.StatusOK)
	call(t, before, http.MethodGet, queryPath, "", "", nil, http.StatusOK)
	oldOwnerLogin := call(t, before, http.MethodPost, "/api/v1/auth/login", passwordLogin, "", nil, http.StatusOK)
	ownerCookies := oldOwnerLogin.Result().Cookies()
	if len(ownerCookies) != 2 {
		t.Fatal("database login did not issue access and refresh cookies")
	}

	after := newServer("false")
	for _, tc := range []struct {
		name, path, bearer string
		cookies            []*http.Cookie
	}{
		{name: "old cookie", path: guardConfig, cookies: legacyCookies},
		{name: "signed legacy bearer", path: guardConfig, bearer: signed.Token},
		{name: "explicitly enabled query fallback", path: queryPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call(t, after, http.MethodGet, tc.path, "", tc.bearer, tc.cookies, http.StatusUnauthorized)
		})
	}
	for _, tc := range []struct {
		path, body string
		cookies    []*http.Cookie
	}{
		{path: "/api/v1/auth/login", body: derivedLogin},
		{path: "/api/auth/login", body: derivedLogin},
		{path: "/api/auth/telegram-callback", body: widgetBody},
		{path: "/api/auth/refresh", cookies: ownerCookies},
	} {
		t.Run(tc.path, func(t *testing.T) {
			denied := call(t, after, http.MethodPost, tc.path, tc.body, "", tc.cookies, http.StatusForbidden)
			if len(denied.Result().Cookies()) != 0 || strings.Contains(denied.Body.String(), `"access_token"`) {
				t.Fatal("refused legacy auth endpoint issued session credentials")
			}
			if tc.path == "/api/v1/auth/login" && !strings.Contains(denied.Body.String(), `"code":"LEGACY_AUTH_DISABLED"`) {
				t.Fatal("v1 login did not report that legacy authentication is disabled")
			}
		})
	}
	if widgetReplays != 1 {
		t.Fatal("disabled legacy widget reached its replay store")
	}
	call(t, after, http.MethodPost, "/api/v1/auth/refresh", "", "", legacyCookies, http.StatusUnauthorized)

	staleSession := call(t, after, http.MethodGet, "/api/v1/auth/session", "", "", legacyCookies, http.StatusOK)
	if !strings.Contains(staleSession.Body.String(), `"authenticated":false`) ||
		!strings.Contains(staleSession.Body.String(), `"legacy_token_auth":false`) {
		t.Fatal("session probe still advertised legacy authentication")
	}

	assertOwner := func(passwordCookies []*http.Cookie) {
		t.Helper()
		session := call(t, after, http.MethodGet, "/api/v1/auth/session", "", "", passwordCookies, http.StatusOK)
		var body struct {
			Data struct {
				Authenticated bool   `json:"authenticated"`
				LegacyAccess  bool   `json:"legacy_admin_access"`
				LegacyAuth    bool   `json:"legacy_token_auth"`
				UserID        string `json:"user_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(session.Body.Bytes(), &body); err != nil || !body.Data.Authenticated ||
			!body.Data.LegacyAccess || body.Data.LegacyAuth || body.Data.UserID != owner.UserID {
			t.Fatal("database owner session or original permissions changed", err)
		}
		call(t, after, http.MethodGet, guardConfig, "", "", passwordCookies, http.StatusOK)
	}
	assertOwner(ownerCookies)
	rotated := call(t, after, http.MethodPost, "/api/v1/auth/refresh", "", "", ownerCookies, http.StatusOK)
	assertOwner(rotated.Result().Cookies())
	fresh := call(t, after, http.MethodPost, "/api/v1/auth/login", passwordLogin, "", nil, http.StatusOK)
	assertOwner(fresh.Result().Cookies())
}
