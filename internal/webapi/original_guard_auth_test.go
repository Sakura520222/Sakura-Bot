// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestPasswordOwnerCanAccessOriginalGuard(t *testing.T) {
	ids := setupTestIdentityService(t)
	owner, err := ids.SetupLocalAdmin(t.Context(), "original-owner", "Original owner", "Fixture-owner-2026!")
	if err != nil {
		t.Fatal(err)
	}
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nREPORT_ADMIN_IDS=42\n")
	logger := webTestLogger()
	service := guard.NewService(nil, cfg, nil, nil, logger)
	server := New(Deps{Config: cfg, Guard: service, Identity: ids, Logger: logger})

	login := webTestResponse(t, server, http.MethodPost, "/api/v1/auth/login",
		`{"username":"original-owner","password":"Fixture-owner-2026!"}`, "", http.StatusOK)
	req := httptest.NewRequest(http.MethodGet, "/api/guard/config", nil)
	for _, cookie := range login.Result().Cookies() {
		req.AddCookie(cookie)
	}
	res := httptest.NewRecorder()
	server.ServeHTTP(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"defaults"`) {
		t.Fatalf("original Guard config should be visible to the password owner, got %d", res.Code)
	}

	check := server.withGuard(func(w http.ResponseWriter, _ *http.Request, _ *guard.Service, actor any) {
		if id, ok := actor.(guard.WebConsoleAdmin); !ok || id.String() != "webui:"+owner.UserID {
			t.Fatalf("unexpected reviewer audit identity %T", actor)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	for _, test := range []struct {
		name, tenantID, role string
		isOwner              bool
		want                 int
	}{
		{"original owner", tenant.DefaultTenantID, tenant.RoleTenantOwner, true, http.StatusNoContent},
		{"ordinary tenant owner", tenant.DefaultTenantID, tenant.RoleTenantOwner, false, http.StatusForbidden},
		{"platform owner in another tenant", "another-tenant", tenant.RoleTenantOwner, true, http.StatusForbidden},
		{"platform owner without management role", tenant.DefaultTenantID, tenant.RoleAnalyst, true, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/guard/config", nil)
			ctx := ContextWithUser(r.Context(), WebUIUser{UserID: owner.UserID, IsPlatformOwner: test.isOwner})
			ctx = tenant.WithContext(ctx, tenant.Context{TenantID: test.tenantID, Roles: []string{test.role}})
			w := httptest.NewRecorder()
			check.ServeHTTP(w, r.WithContext(ctx))
			if w.Code != test.want {
				t.Fatalf("Guard status %d, want %d", w.Code, test.want)
			}
		})
	}
}
