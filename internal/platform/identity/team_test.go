// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package identity

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func teamTestSchema(t *testing.T, svc *Service) {
	t.Helper()
	for _, stmt := range []string{
		`CREATE TABLE team_invitations (id TEXT PRIMARY KEY,tenant_id TEXT,target_user_id TEXT,inviter_id TEXT,role TEXT,community_ids TEXT,status TEXT,expires_at TEXT,created_at TEXT)`,
		`CREATE TABLE team_community_grants (tenant_id TEXT,user_id TEXT,community_id TEXT,role TEXT,PRIMARY KEY (tenant_id,user_id,community_id))`,
		`CREATE TABLE team_audit_events (id TEXT PRIMARY KEY,tenant_id TEXT,actor_id TEXT,action TEXT,target_id TEXT,created_at TEXT)`,
	} {
		if _, err := svc.platform.Raw().Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func registerTeamUser(t *testing.T, s *Service, username string) *SessionTokens {
	t.Helper()
	_, err := s.CreateInviteCode(t.Context(), "", "JOIN-"+username, 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.RegisterWithInvite(t.Context(), "JOIN-"+username, username, username, "TestPassword1234", username, "en-US", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func teamCtx(ctx context.Context, tid, actor string) context.Context {
	return tenant.WithContext(ctx, tenant.Context{TenantID: tid, ActorID: actor})
}

func TestTeamInvitationsSwitchScopeAndRemoval(t *testing.T) {
	s := openFullIdentityTestDB(t)
	teamTestSchema(t, s)
	a := registerTeamUser(t, s, "alice")
	b := registerTeamUser(t, s, "bob")
	c := registerTeamUser(t, s, "carol")
	tid := a.Principal.TenantID
	owner := teamCtx(t.Context(), tid, a.Principal.UserID)
	if _, err := s.SwitchTenant(t.Context(), b.AccessToken, tid, "", ""); !errors.Is(err, ErrTeamDenied) {
		t.Fatalf("switch without membership: %v", err)
	}
	edit := CommunityEdit{Name: "Second community", Slug: "second", Locale: "en-US", Policy: tenant.AdminSyncModerator}
	id, err := s.SaveCommunity(owner, "", edit, nil)
	if err != nil {
		t.Fatal(err)
	}
	var primary string
	if err := s.platform.Raw().QueryRow(`SELECT id FROM communities WHERE tenant_id=? AND slug='default'`, tid).Scan(&primary); err != nil {
		t.Fatal(err)
	}
	assignment := TeamAssignment{Role: tenant.RoleCommunityAdmin, CommunityIDs: []string{id}}
	if _, err := s.InviteTeammate(owner, "bob", TeamAssignment{Role: tenant.RoleTenantOwner}); !errors.Is(err, ErrTeamInput) {
		t.Fatalf("invite owner %v", err)
	}
	invite, err := s.InviteTeammate(owner, "bob", assignment)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RespondTeamInvite(t.Context(), c.Principal.UserID, invite, true, nil); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("wrong recipient %v", err)
	}
	blocked := errors.New("member limit")
	if err := s.RespondTeamInvite(t.Context(), b.Principal.UserID, invite, true, func(context.Context, *sql.Tx, string) error { return blocked }); !errors.Is(err, blocked) {
		t.Fatalf("quota rollback %v", err)
	}
	if err := s.RespondTeamInvite(t.Context(), b.Principal.UserID, invite, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RespondTeamInvite(t.Context(), b.Principal.UserID, invite, true, nil); err != nil {
		t.Fatal(err)
	}
	switched, err := s.SwitchTenant(t.Context(), b.AccessToken, tid, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyAccessSession(t.Context(), b.AccessToken); !errors.Is(err, ErrSessionInvalid) {
		t.Errorf("old access %v", err)
	}
	if _, err := s.RefreshSession(t.Context(), b.RefreshToken, "", ""); !errors.Is(err, ErrSessionInvalid) {
		t.Errorf("old refresh %v", err)
	}
	p, err := s.VerifyAccessSession(t.Context(), switched.AccessToken)
	if err != nil || p.TenantID != tid || p.Roles[0] != tenant.RoleCommunityMember {
		t.Fatalf("team context %+v %v", p, err)
	}
	member := teamCtx(t.Context(), tid, b.Principal.UserID)
	grants, err := s.CommunityGrants(member)
	if err != nil || len(grants) != 1 || grants[id] != tenant.RoleCommunityAdmin {
		t.Fatalf("grant set %v %v", grants, err)
	}
	if _, err := s.SaveCommunity(member, primary, edit, nil); !errors.Is(err, ErrTeamDenied) {
		t.Fatalf("other community %v", err)
	}
	if _, err := s.SaveCommunity(member, id, edit, nil); err != nil {
		t.Fatalf("delegated community edit %v", err)
	}
	if _, err := s.TeamOverview(member); !errors.Is(err, ErrTeamDenied) {
		t.Fatalf("team roster while scoped: %v", err)
	}
	assignment.Role = tenant.RoleModerator
	if err := s.ChangeTeamMember(owner, b.Principal.UserID, &assignment, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveCommunity(member, id, edit, nil); !errors.Is(err, ErrTeamDenied) {
		t.Fatalf("old admin role still effective: %v", err)
	}
	if err := s.ChangeTeamMember(owner, a.Principal.UserID, nil, false); !errors.Is(err, ErrTeamDenied) {
		t.Fatalf("owner removal: %v", err)
	}
	if err := s.ChangeTeamMember(owner, b.Principal.UserID, nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TeamOverview(owner); !errors.Is(err, ErrTeamDenied) {
		t.Fatalf("former owner: %v", err)
	}
	if _, err := s.TeamOverview(member); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeTeamMember(member, a.Principal.UserID, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyAccessSession(t.Context(), a.AccessToken); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("removed member access %v", err)
	}
	if _, err := s.RefreshSession(t.Context(), a.RefreshToken, "", ""); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("removed member refresh %v", err)
	}
	if _, err := s.VerifyAccessSession(t.Context(), c.AccessToken); err != nil {
		t.Fatalf("unrelated tenant affected %v", err)
	}
}
