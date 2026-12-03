// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/botcmd"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/breakglass"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLTenantOwnerDeniedPlatformAdminMatrix(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	migrate, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	migrate.LockName = "admin-matrix-" + database.NewUUIDv7Hex()
	if _, err := migrate.Apply(ctx, raw); err != nil {
		t.Fatal(err)
	}
	mgr := &db.Manager{DB: raw}
	pltf := mgr.PlatformDB()
	repo := tenantstore.NewRepository(pltf)
	ident := identity.NewService(pltf, database.DialectMySQL)
	support := breakglass.New(pltf, database.DialectMySQL, time.Now)
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nSAKURA_LEGACY_ADMIN_AUTH=false\n")
	var processCalls int
	commandRouter := botcmd.NewRouter(botcmd.Deps{
		Config: cfg, WorkDir: t.TempDir(), Logger: webTestLogger(),
		TriggerRestart:        func(string) { processCalls++ },
		TriggerShutdown:       func() { processCalls++ },
		TriggerReleaseRestart: func(string, string, string) { processCalls++ },
	})
	s := New(Deps{Config: cfg, DB: mgr, Identity: ident, TenantRepo: repo, BreakGlass: support, CommandRouter: commandRouter, Logger: webTestLogger()})
	t.Cleanup(s.ClosePrivateKnowledge)
	// Register the original deployment's legacy routes as well as the v1 API.
	routes := s.routes()

	issue := func(p identity.Principal) *identity.SessionTokens {
		t.Helper()
		sess, err := ident.IssueSessionForPrincipal(ctx, p, "192.0.2.42", "fixture")
		if err != nil || sess == nil || sess.AccessToken == "" || sess.CSRFToken == "" {
			t.Fatalf("cannot issue database session: %v", err)
		}
		return sess
	}
	platform, err := ident.SetupLocalAdmin(ctx, "matrix_platform", "Matrix platform owner", "SyntheticMatrix!2026")
	if err != nil {
		t.Fatal(err)
	}
	platformSession := issue(*platform)
	foreign, _, err := repo.CreateTenant(ctx, "admin-matrix-tenant", "Admin Matrix Tenant", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	tenantSession := func(tid, username, role string) *identity.SessionTokens {
		t.Helper()
		uid := database.NewUUIDv7Hex()
		if _, err := raw.ExecContext(ctx, `INSERT INTO platform_users(id,username,display_name) VALUES(?,?,'Fixture tenant member')`, uid, username); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, `INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, tid, uid, role); err != nil {
			t.Fatal(err)
		}
		return issue(identity.Principal{UserID: uid, Username: username, TenantID: tid, Roles: []string{role}})
	}
	foreignSession := tenantSession(foreign.ID, "matrix_tenant_owner", tenant.RoleTenantOwner)
	defaultAdminSession := tenantSession(tenant.DefaultTenantID, "matrix_default_admin", tenant.RoleTenantAdmin)

	const origin = "https://console.example.test"
	request := func(t *testing.T, method, path, body string, session *identity.SessionTokens) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		if _, pattern := routes.Handler(r); pattern == "" || pattern == "/" {
			t.Fatalf("%s %s is not mounted for this method", method, path)
		}
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", session.CSRFToken)
		r.Header.Set("X-Tenant-ID", session.Principal.TenantID)
		r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: session.AccessToken})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	checkTenantSession := func(session *identity.SessionTokens, role string, legacyAllowed bool) {
		t.Helper()
		var auth struct {
			Data struct {
				Authenticated   bool     `json:"authenticated"`
				TenantID        string   `json:"tenant_id"`
				IsPlatformOwner bool     `json:"is_platform_owner"`
				Roles           []string `json:"roles"`
				LegacyAccess    bool     `json:"legacy_admin_access"`
			}
		}
		w := request(t, "GET", "/api/v1/auth/session", "", session)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &auth) != nil || !auth.Data.Authenticated ||
			auth.Data.TenantID != session.Principal.TenantID || auth.Data.IsPlatformOwner || !slices.Contains(auth.Data.Roles, role) ||
			auth.Data.LegacyAccess != legacyAllowed {
			t.Fatalf("fixture did not authenticate as %s: %d %s", session.Principal.Username, w.Code, w.Body)
		}
	}
	checkTenantSession(foreignSession, tenant.RoleTenantOwner, false)
	checkTenantSession(defaultAdminSession, tenant.RoleTenantAdmin, true)

	// Use a real ticket for the intentionally indistinguishable Break-Glass 404s.
	defaultOwner := tenant.WithContext(ctx, tenant.DefaultSelfHostedContext(platform.UserID, "en-US"))
	chat, err := repo.BindManagedChat(defaultOwner, tenant.DefaultCommunityID, -1000000000147, tenant.ChatTypeChannel, "Matrix fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	ticketBody, err := json.Marshal(breakglass.Request{
		Scope:  breakglass.Scope{Tenant: chat.TenantID, Community: chat.CommunityID, Asset: chat.ID, Kind: breakglass.Diagnostic},
		Reason: "Synthetic matrix fixture", Minutes: 15,
	})
	if err != nil {
		t.Fatal(err)
	}
	const breakGlass = "/api/v1/admin/break-glass"
	var ticket struct{ Data breakglass.Ticket }
	w := request(t, "POST", breakGlass+"/tickets", string(ticketBody), platformSession)
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &ticket) != nil || ticket.Data.ID == "" {
		t.Fatalf("platform owner could not create fixture ticket: %d %s", w.Code, w.Body)
	}
	ticketPath := breakGlass + "/tickets/" + ticket.Data.ID
	readAudit := func() json.RawMessage {
		t.Helper()
		w := request(t, "GET", ticketPath+"/audit", "", platformSession)
		var out struct{ Data json.RawMessage }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Data) == 0 {
			t.Fatalf("platform owner could not read fixture ticket audit: %d %s", w.Code, w.Body)
		}
		return out.Data
	}
	auditBefore := readAudit()

	const admin = "/api/v1/admin"
	const requirePlatform = "PLATFORM_ADMIN_REQUIRED"
	const fixtureID = "00000000000040008000000000000001"
	for _, tc := range []struct {
		method, path, body, code string
	}{
		{"GET", "/telegram/main-transport", "", requirePlatform},
		{"GET", "/telegram/webhooks/main", "", requirePlatform},
		{"POST", "/telegram/webhooks/main/101/retry", "", requirePlatform},
		{"GET", "/telegram/userbots/settings", "", requirePlatform},
		{"PUT", "/telegram/userbots/settings", `{"enabled":true}`, requirePlatform},
		{"HEAD", "/telegram/userbots/settings", "", requirePlatform},
		{"GET", "/channel-mappings", "", "ORIGINAL_OWNER_REQUIRED"},
		{"GET", "/channel-mappings/assets", "", "ORIGINAL_OWNER_REQUIRED"},
		{"PUT", "/channel-mappings/" + fixtureID, `{}`, "ORIGINAL_OWNER_REQUIRED"},
		{"GET", "/operations", "", "PLATFORM_OPS_REQUIRED"},
		{"GET", "/deployment-settings", "", requirePlatform},
		{"PUT", "/deployment-settings", `{}`, requirePlatform},
		{"POST", "/deployment-settings/apply", `{}`, requirePlatform},
		{"GET", "/overview", "", requirePlatform},
		{"GET", "/registration", "", requirePlatform},
		{"PUT", "/registration", `{}`, requirePlatform},
		{"GET", "/invites", "", requirePlatform},
		{"POST", "/invites", `{}`, requirePlatform},
		{"DELETE", "/invites/MATRIX-FIXTURE", "", requirePlatform},
		{"GET", "/billing/tenants", "", requirePlatform},
		{"GET", "/billing/reconciliation", "", requirePlatform},
		{"POST", "/billing/tenants/" + foreign.ID + "/paid-terms", `{}`, requirePlatform},
		{"GET", "/tenant-lifecycle", "", requirePlatform},
		{"POST", "/model-prices", `{}`, requirePlatform},
		{"GET", "/model-prices", "", requirePlatform},
		{"GET", "/model-prices/catalog", "", requirePlatform},
		{"GET", "/inference-reviews", "", requirePlatform},
		{"GET", "/inference-reviews/" + fixtureID + "/prices", "", requirePlatform},
		{"POST", "/inference-reviews/" + fixtureID, `{}`, requirePlatform},
		{"GET", "/billing/payment-reviews", "", "FORBIDDEN"},
		{"POST", "/billing/payment-reviews/retire-order-" + fixtureID, `{"action":"retirement_reconciled","confirm":true,"evidence":"fixture"}`, "FORBIDDEN"},
		{"GET", "/media/migration", "", "FORBIDDEN"},
		{"GET", "/shared-knowledge", "", requirePlatform},
		{"POST", "/shared-knowledge/" + fixtureID, `{"approve":true}`, requirePlatform},
		{"GET", "/break-glass/tickets", "", "SUPPORT_FORBIDDEN"},
		{"POST", "/break-glass/tickets", string(ticketBody), "SUPPORT_FORBIDDEN"},
		{"GET", "/break-glass/operators", "", "SUPPORT_FORBIDDEN"},
		{"POST", "/break-glass/operators", `{"username":"matrix_tenant_owner","enabled":true}`, "SUPPORT_FORBIDDEN"},
		{"GET", "/break-glass/tickets/" + ticket.Data.ID + "/audit", "", "SUPPORT_NOT_AVAILABLE"},
		{"POST", "/break-glass/tickets/" + ticket.Data.ID + "/read", "", "SUPPORT_NOT_AVAILABLE"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := request(t, tc.method, admin+tc.path, tc.body, foreignSession)
			want := http.StatusForbidden
			if tc.code == "SUPPORT_NOT_AVAILABLE" {
				want = http.StatusNotFound
			}
			if tc.method == http.MethodHead && w.Code == want && w.Body.Len() == 0 {
				return
			}
			var out struct{ Code string }
			if w.Code != want || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Code != tc.code {
				t.Fatalf("got %d %s, want %d %s", w.Code, w.Body, want, tc.code)
			}
		})
	}
	if !bytes.Equal(auditBefore, readAudit()) {
		t.Fatal("denied access modified the platform ticket audit")
	}

	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/tables"},
		{"GET", "/api/tables/summaries"},
		{"GET", "/api/tables/summaries/rows"},
		{"POST", "/api/tables/summaries/rows"},
		{"PUT", "/api/tables/summaries/rows/1"},
		{"DELETE", "/api/tables/summaries/rows/1"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := request(t, tc.method, tc.path, `{}`, foreignSession)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "当前账号无权访问该管理接口") {
				t.Fatalf("foreign tenant received %d %s, want legacy permission denial", w.Code, w.Body)
			}
			w = request(t, tc.method, tc.path, `{}`, platformSession)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "该接口仅限平台所有者使用") {
				t.Fatalf("platform owner received %d %s, want SaaS raw-table denial", w.Code, w.Body)
			}
		})
	}

	t.Run("legacy commands", func(t *testing.T) {
		const commands = "/api/commands"
		var catalogue struct {
			Success bool
			Data    struct{ Total int }
		}
		w := request(t, "GET", commands, "", platformSession)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &catalogue) != nil || !catalogue.Success || catalogue.Data.Total == 0 {
			t.Fatalf("platform owner cannot read command catalogue: %d %s", w.Code, w.Body)
		}
		confirmed := `{"params":{},"confirm":true,"confirm_text":` + strconv.Quote(botcmd.DangerConfirmText) + `}`
		for _, tc := range []struct {
			session *identity.SessionTokens
			message string
		}{
			{foreignSession, "当前账号无权访问该管理接口"},
			{defaultAdminSession, "该接口仅限平台所有者使用"},
		} {
			for _, call := range []struct{ method, path, body string }{
				{"GET", commands, ""},
				{"POST", commands + "/restart/execute", confirmed},
			} {
				w := request(t, call.method, call.path, call.body, tc.session)
				if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), tc.message) {
					t.Fatalf("%s %s as %s received %d %s, want command permission denial", call.method, call.path, tc.session.Principal.Username, w.Code, w.Body)
				}
			}
		}
		for _, command := range []string{"restart", "shutdown", "update", "db_clear"} {
			w := request(t, "POST", commands+"/"+command+"/execute", confirmed, platformSession)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "SaaS 托管模式禁止通过命令执行宿主机进程操作或清空数据库") {
				t.Fatalf("SaaS platform owner %s received %d %s, want execution disabled", command, w.Code, w.Body)
			}
		}
		if processCalls != 0 {
			t.Fatalf("blocked commands invoked %d process operations", processCalls)
		}
	})
}
