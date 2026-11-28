// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/lifecycle"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLMemberLifecycleNoticesHTTP(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	runner.LockName = "member-notice-" + database.NewUUIDv7Hex()
	_, err = runner.Apply(ctx, raw)
	must(err)
	mgr := &db.Manager{DB: raw}
	pdb := mgr.PlatformDB()
	ident := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	service := lifecycle.New(pdb, database.DialectMySQL, nil, "", nil, "")
	server := New(Deps{
		DB: mgr, Identity: ident, TenantRepo: repo, TenantLifecycle: service, ControlPlane: true,
		Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), Logger: webTestLogger(),
	})
	a, _, err := repo.CreateTenant(ctx, "notice-alpha", "Alpha", "en-US", "UTC")
	must(err)
	b, _, err := repo.CreateTenant(ctx, "notice-beta", "Beta", "en-US", "UTC")
	must(err)
	c, _, err := repo.CreateTenant(ctx, "notice-restricted", "Restricted", "en-US", "UTC")
	must(err)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, query, args...)
		must(err)
	}
	account := func(tid, role string) *identity.SessionTokens {
		t.Helper()
		uid := database.NewUUIDv7Hex()
		exec("INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)", uid, uid, "Fixture")
		exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')", tid, uid, role)
		tokens, err := ident.IssueSessionForPrincipal(ctx, identity.Principal{
			UserID: uid, TenantID: tid, Roles: []string{role},
		}, "192.0.2.2", "fixture")
		must(err)
		return tokens
	}
	firstOwner := account(a.ID, tenant.RoleTenantOwner)
	restrictedOwner := account(c.ID, tenant.RoleTenantOwner)
	member := account(b.ID, tenant.RoleAnalyst)
	const ownerPassword = "fixture-owner-password-2026"
	_, err = ident.SetupLocalAdmin(ctx, "fixture_platform_owner", "Fixture owner", ownerPassword)
	must(err)
	outsider, err := ident.LoginWithPassword(ctx, "fixture_platform_owner", ownerPassword, "192.0.2.3", "fixture")
	must(err)
	exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'analyst','active'),(?,?,'analyst','revoked')",
		a.ID, member.Principal.UserID, c.ID, member.Principal.UserID)

	const base = "/api/v1/tenant/lifecycle"
	call := func(method, address, body string, user *identity.SessionTokens, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "https://console.test"+base+address, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://console.test")
		if user != nil {
			req.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: user.AccessToken})
			req.Header.Set("X-CSRF-Token", user.CSRFToken)
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, address, w.Code, want, w.Body)
		}
		return w
	}
	notice := func(user *identity.SessionTokens) []lifecycle.MemberNotice {
		t.Helper()
		w := call(http.MethodGet, "/notices", "", user, http.StatusOK)
		if w.Header().Get("Cache-Control") != "no-store" ||
			strings.Contains(w.Body.String(), "receipt") || strings.Contains(w.Body.String(), "reason_code") {
			t.Fatalf("notice response exposed private state: %s", w.Body)
		}
		var env struct {
			Data struct{ Items []lifecycle.MemberNotice }
		}
		must(json.Unmarshal(w.Body.Bytes(), &env))
		if env.Data.Items == nil {
			t.Fatal("notice response must contain a list")
		}
		return env.Data.Items
	}
	call(http.MethodGet, "/notices", "", nil, http.StatusUnauthorized)
	if items := notice(member); len(items) != 0 {
		t.Fatalf("unexpected initial notice: %v", items)
	}
	call(http.MethodPost, "/deletion", `{"confirm_tenant":"`+a.ID+`"}`, firstOwner, http.StatusAccepted)
	call(http.MethodPost, "/deletion", `{"confirm_tenant":"`+c.ID+`"}`, restrictedOwner, http.StatusAccepted)
	var deadline int64
	must(raw.QueryRowContext(ctx, "SELECT deadline FROM tenant_erasure_jobs WHERE tenant_id=?", a.ID).Scan(&deadline))
	if items := notice(member); len(items) != 1 || items[0] != (lifecycle.MemberNotice{TenantID: a.ID, TenantName: "Alpha", Status: "cooling", Deadline: deadline}) {
		t.Fatalf("incorrect notice while signed into Beta: %v", items)
	}
	if items := notice(outsider); len(items) != 0 {
		t.Fatalf("platform owner saw notices without membership: %v", items)
	}
	exec("UPDATE tenant_members SET status='revoked' WHERE tenant_id=? AND user_id=?", a.ID, member.Principal.UserID)
	if items := notice(member); len(items) != 0 {
		t.Fatalf("revoked membership received a notice: %v", items)
	}
	exec("UPDATE tenant_members SET status='active' WHERE tenant_id=? AND user_id=?", a.ID, member.Principal.UserID)
	call(http.MethodPost, "/deletion/cancel", "", firstOwner, http.StatusOK)
	if items := notice(member); len(items) != 0 {
		t.Fatalf("cancelled deletion still appears: %v", items)
	}
}
