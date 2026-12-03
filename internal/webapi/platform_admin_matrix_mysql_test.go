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
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/breakglass"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLTenantOwnerDeniedPlatformAdminMatrix(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	mgr := &db.Manager{DB: raw}
	const auditMarker = "legacy-audit-sensitive-fixture"
	if err := mgr.EnsureAuditSchema(ctx); err != nil {
		t.Fatal(err)
	}
	legacyRow, err := raw.ExecContext(ctx, `INSERT INTO system_audit_logs
		(tenant_id,action,actor,message,created_at) VALUES(?,'fixture.retained','fixture',?,'2000-01-01 00:00:00')`,
		tenant.DefaultTenantID, auditMarker)
	if err != nil {
		t.Fatal(err)
	}
	legacyID, err := legacyRow.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	migrate, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	migrate.LockName = "admin-matrix-" + database.NewUUIDv7Hex()
	if _, err := migrate.Apply(ctx, raw); err != nil {
		t.Fatal(err)
	}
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

	t.Run("legacy audit remains owner only", func(t *testing.T) {
		const statusPath = "/api/system/status"
		const historyPath = "/api/system/audit-logs"

		w := request(t, http.MethodGet, statusPath, "", defaultAdminSession)
		var status struct {
			Data struct {
				Status string
				Audit  struct {
					RecentCount int `json:"recent_count"`
					Recent      []db.AuditRow
				}
			}
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &status) != nil || status.Data.Status == "" {
			t.Fatalf("default tenant admin could not read the working status endpoint: %d %s", w.Code, w.Body)
		}
		if status.Data.Audit.RecentCount != 0 || len(status.Data.Audit.Recent) != 0 || strings.Contains(w.Body.String(), auditMarker) {
			t.Fatalf("status exposed historical audit data to the default tenant admin: %s", w.Body)
		}

		w = request(t, http.MethodGet, historyPath, "", defaultAdminSession)
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), auditMarker) {
			t.Fatalf("history did not deny the default tenant admin: %d %s", w.Code, w.Body)
		}
		w = request(t, http.MethodGet, historyPath, "", platformSession)
		var history struct {
			Data struct{ Items []db.AuditRow }
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &history) != nil ||
			!slices.ContainsFunc(history.Data.Items, func(row db.AuditRow) bool {
				return row.ID == legacyID && row.Message == auditMarker
			}) {
			t.Fatalf("platform owner could not read the historical audit row: %d %s", w.Code, w.Body)
		}

		w = request(t, http.MethodPost, "/api/system/database/cleanup/audit-logs", `{"days":1}`, platformSession)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "SaaS 禁止清理旧审计记录") {
			t.Fatalf("SaaS did not deny the platform owner's legacy audit cleanup: %d %s", w.Code, w.Body)
		}
		var message string
		if err := raw.QueryRowContext(ctx, "SELECT message FROM system_audit_logs WHERE id=? AND tenant_id=?",
			legacyID, tenant.DefaultTenantID).Scan(&message); err != nil || message != auditMarker {
			t.Fatalf("denied cleanup did not preserve the historical row: %q, %v", message, err)
		}
	})

	t.Run("team audit is tenant scoped", func(t *testing.T) {
		samples := []struct {
			session *identity.SessionTokens
			entry   audit.Entry
		}{
			{defaultAdminSession, audit.Entry{Action: "fixture.default", Actor: defaultAdminSession.Principal.UserID, Target: database.NewUUIDv7Hex(), Success: true}},
			{foreignSession, audit.Entry{Action: "fixture.foreign", Actor: foreignSession.Principal.UserID, Target: database.NewUUIDv7Hex(), Success: true}},
		}
		for _, sample := range samples {
			p := sample.session.Principal
			scoped := tenant.WithContext(ctx, tenant.Context{TenantID: p.TenantID, ActorID: p.UserID})
			if err := audit.AppendTenant(scoped, pltf, sample.entry); err != nil {
				t.Fatal(err)
			}
		}
		if err := audit.AppendPlatform(ctx, pltf, audit.Entry{Action: "fixture.platform", Actor: platform.UserID, Success: true}); err != nil {
			t.Fatal(err)
		}
		for _, sample := range samples {
			w := request(t, http.MethodGet, "/api/v1/team/audit-events", "", sample.session)
			var feed struct{ Data audit.Page }
			if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" ||
				json.Unmarshal(w.Body.Bytes(), &feed) != nil || len(feed.Data.Items) != 1 || feed.Data.Next != "" {
				t.Fatalf("%s did not receive exactly one scoped audit item: %d %s", sample.session.Principal.Username, w.Code, w.Body)
			}
			item := feed.Data.Items[0]
			if item.ID == "" || item.CreatedAt.IsZero() || item.Action != sample.entry.Action ||
				item.Actor != sample.entry.Actor || item.Target != sample.entry.Target || item.Success != sample.entry.Success {
				t.Fatalf("%s received an unexpected audit item: %+v", sample.session.Principal.Username, item)
			}
		}
	})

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
