// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/lifecycle"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLTenantErasureSessionCutoff(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	raw.SetMaxOpenConns(8)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	runner.LockName = "session-cutoff-" + database.NewUUIDv7Hex()
	_, err = runner.Apply(ctx, raw)
	must(err)
	manager := &db.Manager{DB: raw}
	pdb := manager.PlatformDB()
	ident := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	life := lifecycle.New(pdb, database.DialectMySQL, nil, "", nil, "")
	a, ac, err := repo.CreateTenant(ctx, "session-cutoff", "Retiring", "en-US", "UTC")
	must(err)
	b, bc, err := repo.CreateTenant(ctx, "session-other", "Other", "en-US", "UTC")
	must(err)
	c, _, err := repo.CreateTenant(ctx, "session-race", "Racing", "en-US", "UTC")
	must(err)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, query, args...)
		must(err)
	}
	const login, password = "fixture_member", "isolated-fixture-member-2026"
	uid, invitee := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
	exec("INSERT INTO platform_users(id,username,display_name) VALUES(?,?,'Fixture'),(?,?,'Invitee')", uid, login, invitee, "fixture_invitee")
	hash, err := identity.HashPassword(password)
	must(err)
	exec("INSERT INTO user_identities(id,user_id,provider,subject,secret_hash) VALUES(?,?,?,?,?)",
		database.NewUUIDv7Hex(), uid, identity.ProviderLocalPassword, login, hash)
	exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status,created_at) VALUES
		(?,?,'tenant_owner','active','2026-01-01'),(?,?,'analyst','active','2026-02-01'),
		(?,?,'analyst','active','2026-03-01'),(?,?,'analyst','active','2026-02-01')`,
		a.ID, uid, b.ID, uid, c.ID, uid, b.ID, invitee)
	issue := func(tid string) *identity.SessionTokens {
		t.Helper()
		tokens, err := ident.IssueSessionForPrincipal(ctx, identity.Principal{UserID: uid, TenantID: tid}, "192.0.2.2", "fixture")
		must(err)
		return tokens
	}
	original, other, racing := issue(a.ID), issue(b.ID), issue(c.ID)
	ownerCtx := tenant.WithContext(ctx, tenant.Context{
		TenantID: a.ID, CommunityID: ac.ID, ActorID: uid, Roles: original.Principal.Roles,
	})
	invite, err := ident.InviteTeammate(ownerCtx, "fixture_invitee", identity.TeamAssignment{Role: tenant.RoleTenantAdmin})
	must(err)
	profile := identity.TelegramOIDCProfile{TelegramID: 1200032, Subject: "verified-fixture", DisplayName: "Fixture", Locale: "en-US"}
	must(ident.LinkTelegram(ctx, original.SessionID, original.AccessToken, profile))
	for _, pair := range []struct{ tid, cid string }{{a.ID, ac.ID}, {b.ID, bc.ID}} {
		digest := sha256.Sum256([]byte(pair.tid))
		exec(`INSERT INTO tenant_api_keys(id,tenant_id,community_id,actor_id,name,scopes,token_hash,expires_at,created_at)
			VALUES(?,?,?,?,'Fixture key',JSON_ARRAY(),?,?,?)`, database.NewUUIDv7Hex(), pair.tid, pair.cid, uid, digest[:],
			time.Now().Add(time.Hour).Unix(), time.Now().Unix())
	}
	server := New(Deps{DB: manager, Identity: ident, TenantRepo: repo, TenantLifecycle: life, ControlPlane: true,
		Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), Logger: webTestLogger()})
	checkHTTP := func(method, address string, who *identity.SessionTokens, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "https://console.test"+address, strings.NewReader("{}"))
		req.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: who.AccessToken})
		req.Header.Set("X-CSRF-Token", who.CSRFToken)
		req.Header.Set("Origin", "https://console.test")
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, address, w.Code, want, w.Body)
		}
		var env struct {
			Data struct {
				TenantID string `json:"tenant_id"`
			}
		}
		if w.Code == http.StatusOK {
			must(json.Unmarshal(w.Body.Bytes(), &env))
		}
		return env.Data.TenantID
	}
	must(life.Schedule(ownerCtx, a.ID))
	if actual := checkHTTP(http.MethodGet, "/api/v1/tenants/current", original, http.StatusOK); actual != a.ID {
		t.Fatal("cooling tenant lost its read session")
	}
	checkHTTP(http.MethodPost, "/api/v1/team/invites", original, http.StatusLocked)
	if err := ident.RespondTeamInvite(ctx, invitee, invite, true, nil); !errors.Is(err, identity.ErrTeamNotFound) {
		t.Fatalf("cooling tenant accepted a team invitation: %v", err)
	}
	refreshed, err := ident.RefreshSession(ctx, original.RefreshToken, "192.0.2.2", "fixture")
	must(err)
	if refreshed.Principal.TenantID != a.ID {
		t.Fatal("a cooling tenant cannot change scope on refresh")
	}
	switchable := issue(b.ID)
	switched, err := ident.SwitchTenant(ctx, switchable.AccessToken, a.ID, "192.0.2.2", "fixture")
	must(err)
	if switched.Principal.TenantID != a.ID {
		t.Fatal("existing member could not switch to a cooling tenant")
	}

	due := time.Now().Add(-time.Second).Unix()
	exec("UPDATE tenant_erasure_jobs SET deadline=?,due_at=? WHERE tenant_id=?", due, due, a.ID)
	if worked, err := life.Step(ctx); !worked || err != nil {
		t.Fatalf("erasure did not start: %v %v", worked, err)
	}
	var revoked, separateKeys int
	must(raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_sessions WHERE tenant_id=? AND revoked_at IS NULL", a.ID).Scan(&revoked))
	must(raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM tenant_api_keys WHERE tenant_id=?", a.ID).Scan(&separateKeys))
	if revoked != 0 || separateKeys != 0 {
		t.Fatalf("erasure left active credentials: sessions=%d keys=%d", revoked, separateKeys)
	}
	must(raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM tenant_api_keys WHERE tenant_id=?", b.ID).Scan(&separateKeys))
	if separateKeys != 1 {
		t.Fatal("erasure affected another tenant's key")
	}
	checkHTTP(http.MethodGet, "/api/v1/tenants/current", refreshed, http.StatusUnauthorized)
	if actual := checkHTTP(http.MethodGet, "/api/v1/tenants/current", other, http.StatusOK); actual != b.ID {
		t.Fatal("erasure affected a session in another tenant")
	}
	if _, err := ident.SwitchTenant(ctx, other.AccessToken, a.ID, "192.0.2.2", "fixture"); !errors.Is(err, identity.ErrTeamNotFound) {
		t.Fatalf("switched into a deleting tenant: %v", err)
	}
	local, err := ident.LoginWithPassword(ctx, login, password, "192.0.2.2", "fixture")
	must(err)
	telegram, err := ident.TelegramConsoleSession(ctx, profile, "", "192.0.2.2", "fixture", false)
	must(err)
	for _, result := range []*identity.SessionTokens{local, telegram} {
		if result.Principal.TenantID != b.ID || !slices.Equal(result.Principal.Roles, []string{tenant.RoleAnalyst}) {
			t.Fatalf("login selected a retiring membership or role: %s %v", result.Principal.TenantID, result.Principal.Roles)
		}
	}

	// Check the tenant status boundary independently of bulk revocation. An
	// issuer already waiting for the tenant lock must see the committed state.
	tx, err := raw.BeginTx(ctx, nil)
	must(err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "UPDATE tenants SET status='deleting' WHERE id=?", c.ID)
	must(err)
	verify, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	mint := make(chan error, 1)
	go func() {
		_, err := ident.IssueSessionForPrincipal(verify, identity.Principal{UserID: uid, TenantID: c.ID}, "192.0.2.2", "fixture")
		mint <- err
	}()
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for raw.Stats().InUse < 2 {
		select {
		case err := <-mint:
			t.Fatalf("issuer returned before checking the tenant lock: %v", err)
		case <-deadline:
			t.Fatal("issuer did not reach the tenant lock")
		case <-tick.C:
		}
	}
	must(tx.Commit())
	if err := <-mint; !errors.Is(err, identity.ErrNoTenantMembership) {
		t.Fatalf("issuer created a session after deletion began: %v", err)
	}
	if _, err := ident.VerifyAccessSession(ctx, racing.AccessToken); !errors.Is(err, identity.ErrSessionInvalid) {
		t.Fatalf("unrevoked session ignored tenant state: %v", err)
	}
	if _, err := ident.RefreshSession(ctx, racing.RefreshToken, "192.0.2.2", "fixture"); !errors.Is(err, identity.ErrSessionInvalid) {
		t.Fatalf("unrevoked refresh ignored tenant state: %v", err)
	}
	if err := ident.LinkTelegram(ctx, racing.SessionID, racing.AccessToken, profile); !errors.Is(err, identity.ErrSessionInvalid) {
		t.Fatalf("late identity link ignored tenant state: %v", err)
	}
	if _, err := ident.SwitchTenant(ctx, racing.AccessToken, b.ID, "192.0.2.2", "fixture"); !errors.Is(err, identity.ErrTeamDenied) {
		t.Fatalf("source session ignored tenant state on switch: %v", err)
	}
}
