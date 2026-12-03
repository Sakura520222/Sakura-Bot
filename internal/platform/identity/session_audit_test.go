// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package identity

import (
	"context"
	"errors"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestSessionAuditAtomicIssueRotationAndRevocation(t *testing.T) {
	svc := setupIdentityTestDB(t)
	raw := svc.platform.Raw()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, query, args...)
		must(err)
	}
	exec(`CREATE TABLE audit_events (event_id TEXT PRIMARY KEY, tenant_id TEXT, scope TEXT NOT NULL, actor_id TEXT NOT NULL,
		action TEXT NOT NULL, target_id TEXT, success BOOLEAN NOT NULL)`)
	a, b := tenant.DefaultTenantID, database.NewUUIDv7Hex()
	exec(`INSERT INTO tenants(id,status) VALUES(?,'active')`, b)
	seed := func(name string, owner bool) string {
		t.Helper()
		id := database.NewUUIDv7Hex()
		exec(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone,is_platform_owner,created_at,updated_at)
			VALUES(?,?,?,'active','en-US','UTC',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, id, name, name, owner)
		for _, tid := range []string{a, b} {
			exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status,created_at,updated_at)
				VALUES(?,?,'tenant_owner','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, tid, id)
		}
		return id
	}
	user, owner := seed("audit_member", false), seed("audit_owner", true)
	// The caller's ambient tenant must never override the verified session.
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: b, ActorID: owner})
	issued := func(who, tid string, marked context.Context) *SessionTokens {
		t.Helper()
		tokens, err := svc.IssueSessionForPrincipal(marked, Principal{UserID: who, TenantID: tid}, "192.0.2.1", "fixture")
		must(err)
		return tokens
	}
	assertActive := func(tokens *SessionTokens, want bool) {
		t.Helper()
		_, err := svc.VerifyAccessSession(ctx, tokens.AccessToken)
		if want && err != nil || !want && !errors.Is(err, ErrSessionInvalid) {
			t.Fatalf("unexpected session validity: want active=%t, error=%v", want, err)
		}
	}
	assertEvents := func(action, actor, tid, target string, count int) {
		t.Helper()
		var got int
		const query = `SELECT COUNT(*) FROM audit_events WHERE action=? AND actor_id=? AND COALESCE(tenant_id,'')=?
			AND COALESCE(target_id,'')=? AND scope=? AND success=TRUE`
		scope := "tenant"
		if tid == "" {
			scope = "platform"
		}
		must(raw.QueryRowContext(ctx, query, action, actor, tid, target, scope).Scan(&got))
		if got != count {
			t.Fatalf("%s %s %s audit count = %d, want %d", scope, action, tid, got, count)
		}
	}
	const login, refresh, logout, logoutAll = "auth.login", "auth.refresh", "auth.logout", "auth.logout_all"
	first := issued(user, a, WithSessionAudit(ctx, login))
	assertEvents(login, user, a, first.SessionID, 1)
	assertEvents(login, user, b, first.SessionID, 0)
	platform := issued(owner, a, WithSessionAudit(ctx, login))
	assertEvents(login, owner, "", platform.SessionID, 1)
	other := issued(user, b, ctx)

	exec(`CREATE TRIGGER reject_session_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
	if _, err := svc.IssueSessionForPrincipal(WithSessionAudit(ctx, login), Principal{UserID: user, TenantID: a}, "", ""); !errors.Is(err, ErrSessionAudit) {
		t.Fatalf("issue must fail when audit fails: %v", err)
	}
	var total int
	must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_sessions`).Scan(&total))
	if total != 3 {
		t.Fatalf("unaudited new session persisted: %d sessions", total)
	}
	if _, err := svc.RefreshSession(WithSessionAudit(ctx, refresh), first.RefreshToken, "", ""); !errors.Is(err, ErrSessionAudit) {
		t.Fatalf("rotation must fail when audit fails: %v", err)
	}
	if err := svc.RevokePresentedSessions(WithSessionAudit(ctx, logout), "", other.RefreshToken); !errors.Is(err, ErrSessionAudit) {
		t.Fatalf("single-device revocation must fail when audit fails: %v", err)
	}
	if err := svc.RevokeAllUserSessions(WithSessionAudit(ctx, logoutAll), user); !errors.Is(err, ErrSessionAudit) {
		t.Fatalf("all-device revocation must fail when audit fails: %v", err)
	}
	assertActive(first, true)
	assertActive(other, true)
	exec(`DROP TRIGGER reject_session_audit`)

	rotated, err := svc.RefreshSession(WithSessionAudit(ctx, refresh), first.RefreshToken, "", "")
	must(err)
	assertActive(first, false)
	assertActive(rotated, true)
	assertEvents(refresh, user, a, rotated.SessionID, 1)
	must(svc.RevokePresentedSessions(WithSessionAudit(ctx, logout), "", other.RefreshToken))
	must(svc.RevokePresentedSessions(WithSessionAudit(ctx, logout), "", other.RefreshToken))
	assertActive(other, false)
	assertEvents(logout, user, b, "", 1)

	moreA := issued(user, a, ctx)
	moreB := issued(user, b, ctx)
	must(svc.RevokeAllUserSessions(WithSessionAudit(ctx, logoutAll), user))
	must(svc.RevokeAllUserSessions(WithSessionAudit(ctx, logoutAll), user))
	assertActive(rotated, false)
	assertActive(moreA, false)
	assertActive(moreB, false)
	assertActive(platform, true)
	assertEvents(logoutAll, user, a, "", 1)
	assertEvents(logoutAll, user, b, "", 1)
	morePlatform := issued(owner, b, ctx)
	must(svc.RevokeAllUserSessions(WithSessionAudit(ctx, logoutAll), owner))
	assertActive(platform, false)
	assertActive(morePlatform, false)
	assertEvents(logoutAll, owner, "", "", 1)
}
