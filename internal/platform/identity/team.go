// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrTeamDenied   = errors.New("无权管理此团队或社区")
	ErrTeamInput    = errors.New("团队、角色或社区信息无效")
	ErrTeamConflict = errors.New("目标已是成员，或此邀请或成员状态已变更")
	ErrTeamNotFound = errors.New("未找到对应的团队、账号或邀请")
	communitySlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	teamIDRE        = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

type ResourceAdmission func(context.Context, *sql.Tx, string) error

type TeamAssignment struct {
	Role         string   `json:"role"`
	CommunityIDs []string `json:"community_ids"`
}

type TeamMembership struct {
	TenantID string `json:"tenant_id"`
	Name     string `json:"name"`
	Role     string `json:"role"`
}

type TeamInvitation struct {
	ID         string `json:"id"`
	TenantID   string `json:"tenant_id"`
	TenantName string `json:"tenant_name"`
	Target     string `json:"target"`
	Inviter    string `json:"inviter"`
	ExpiresAt  string `json:"expires_at"`
	TeamAssignment
}

type TeamMember struct {
	UserID      string `json:"user_id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	TeamAssignment
}

type TeamEvent struct {
	ID        string `json:"id"`
	ActorID   string `json:"actor_id"`
	Action    string `json:"action"`
	TargetID  string `json:"target_id"`
	CreatedAt string `json:"created_at"`
}

type TeamOverview struct {
	Members     []TeamMember     `json:"members"`
	Invitations []TeamInvitation `json:"invitations"`
	Events      []TeamEvent      `json:"events"`
}

type CommunityEdit struct {
	Slug   string                 `json:"slug"`
	Name   string                 `json:"name"`
	Locale string                 `json:"locale"`
	Policy tenant.AdminSyncPolicy `json:"telegram_admin_sync_policy"`
}

func teamNow() string { return time.Now().UTC().Format("2006-01-02 15:04:05.000000") }

func (s *Service) Memberships(ctx context.Context, actor string) ([]TeamMembership, error) {
	rows, err := s.platform.Raw().QueryContext(ctx, `SELECT m.tenant_id,t.name,m.role FROM tenant_members m JOIN tenants t ON t.id=m.tenant_id WHERE m.user_id=? AND m.status='active' AND t.status IN ('active','cooling') ORDER BY m.created_at,m.tenant_id`, actor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []TeamMembership{}
	for rows.Next() {
		var m TeamMembership
		if err := rows.Scan(&m.TenantID, &m.Name, &m.Role); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

func (s *Service) TeamInvites(ctx context.Context, actor, tid string) ([]TeamInvitation, error) {
	// Incoming invitations are addressed to the authenticated platform account across its tenants.
	query := `SELECT i.id,i.tenant_id,t.name,u.username,v.username,i.role,i.community_ids,CAST(i.expires_at AS CHAR)
		FROM team_invitations i JOIN tenants t ON t.id=i.tenant_id JOIN platform_users u ON u.id=i.target_user_id
		JOIN platform_users v ON v.id=i.inviter_id WHERE i.status='pending' AND i.expires_at>?`
	args := []any{teamNow()}
	if tid == "" {
		query += " AND i.target_user_id=?"
		args = append(args, actor)
	} else {
		query += ` AND i.tenant_id=? AND EXISTS (SELECT 1 FROM tenant_members m WHERE m.tenant_id=i.tenant_id AND m.user_id=? AND m.status='active' AND m.role='tenant_owner')`
		args = append(args, tid, actor)
	}
	rows, err := s.platform.Raw().QueryContext(ctx, query+" ORDER BY i.id DESC", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []TeamInvitation{}
	for rows.Next() {
		var i TeamInvitation
		var scopes string
		if err := rows.Scan(&i.ID, &i.TenantID, &i.TenantName, &i.Target, &i.Inviter, &i.Role, &scopes, &i.ExpiresAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(scopes), &i.CommunityIDs); err != nil {
			return nil, err
		}
		result = append(result, i)
	}
	return result, rows.Err()
}

func (s *Service) communityGrants(ctx context.Context, tid, uid string) (map[string]string, error) {
	rows, err := s.platform.Raw().QueryContext(ctx, `SELECT community_id,role FROM team_community_grants WHERE tenant_id=? AND user_id=?`, tid, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, role string
		if err := rows.Scan(&id, &role); err != nil {
			return nil, err
		}
		out[id] = role
	}
	return out, rows.Err()
}

// CommunityGrants can only be obtained for the actor of an authenticated tenant context.
func (s *Service) CommunityGrants(ctx context.Context) (map[string]string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.communityGrants(ctx, tc.TenantID, tc.ActorID)
}

func (s *Service) switchableTx(ctx context.Context, tid string, fn func(*sql.Tx) error) error {
	return s.tenantStatusTx(ctx, tid, false, fn)
}
func (s *Service) tenantStatusTx(ctx context.Context, tid string, allowCooling bool, fn func(*sql.Tx) error) error {
	tx, err := s.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = s.lockTenantStatus(ctx, tx, tid, allowCooling)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTeamNotFound
	}
	if err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) lockTenantStatus(ctx context.Context, tx *sql.Tx, tid string, allowCooling bool) error {
	var id string
	//nolint:tenantsql // tenant writes and session transitions lock the explicit tenant before authorization.
	q := "SELECT id FROM tenants WHERE id=? AND status='active'"
	if allowCooling {
		q = "SELECT id FROM tenants WHERE id=? AND status IN ('active','cooling')"
	}
	return tx.QueryRowContext(ctx, s.locked(q), tid).Scan(&id)
}

func memberRole(ctx context.Context, tx *sql.Tx, tid, uid string) (string, error) {
	var role string
	err := tx.QueryRowContext(ctx, `SELECT m.role FROM tenant_members m JOIN platform_users u ON u.id=m.user_id WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND u.status='active'`, tid, uid).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrTeamNotFound
	}
	return role, err
}

func requireTeamOwner(ctx context.Context, tx *sql.Tx, tid, uid string) error {
	role, err := memberRole(ctx, tx, tid, uid)
	if err != nil {
		return err
	}
	if role != tenant.RoleTenantOwner {
		return ErrTeamDenied
	}
	return nil
}

func teamEvent(ctx context.Context, tx *sql.Tx, tid, actor, action, target string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO team_audit_events (id,tenant_id,actor_id,action,target_id,created_at) VALUES(?,?,?,?,?,?)`, database.NewUUIDv7Hex(), tid, actor, action, target, teamNow())
	return err
}

func (a *TeamAssignment) validate(ctx context.Context, tx *sql.Tx, tid string) error {
	switch a.Role {
	case tenant.RoleTenantAdmin:
		if len(a.CommunityIDs) != 0 {
			return ErrTeamInput
		}
	case tenant.RoleAuditor: // An auditor can be tenant-wide or restricted to selected communities.
	case tenant.RoleCommunityAdmin, tenant.RoleModerator, tenant.RoleOperator, tenant.RoleAnalyst:
		if len(a.CommunityIDs) == 0 {
			return ErrTeamInput
		}
	default:
		return ErrTeamInput
	}
	if len(a.CommunityIDs) > 200 {
		return ErrTeamInput
	}
	slices.Sort(a.CommunityIDs)
	a.CommunityIDs = slices.Compact(a.CommunityIDs)
	for _, id := range a.CommunityIDs {
		if !teamIDRE.MatchString(id) {
			return ErrTeamInput
		}
		var found int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM communities WHERE tenant_id=? AND id=?`, tid, id).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTeamInput
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (a TeamAssignment) baseRole() string {
	if len(a.CommunityIDs) > 0 {
		return tenant.RoleCommunityMember
	}
	return a.Role
}

func (a TeamAssignment) saveGrants(ctx context.Context, tx *sql.Tx, tid, uid string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM team_community_grants WHERE tenant_id=? AND user_id=?`, tid, uid); err != nil {
		return err
	}
	for _, id := range a.CommunityIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO team_community_grants (tenant_id,user_id,community_id,role) VALUES (?,?,?,?)`, tid, uid, id, a.Role); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) InviteTeammate(ctx context.Context, username string, a TeamAssignment) (string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return "", err
	}
	id := database.NewUUIDv7Hex()
	err = s.switchableTx(ctx, tc.TenantID, func(tx *sql.Tx) error {
		if err := requireTeamOwner(ctx, tx, tc.TenantID, tc.ActorID); err != nil {
			return err
		}
		if err := a.validate(ctx, tx, tc.TenantID); err != nil {
			return err
		}
		var userID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM platform_users WHERE username=? AND status='active'`, strings.ToLower(strings.TrimSpace(username))).Scan(&userID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTeamNotFound
		}
		if err != nil {
			return err
		}
		if _, err := memberRole(ctx, tx, tc.TenantID, userID); err == nil {
			return ErrTeamConflict
		} else if !errors.Is(err, ErrTeamNotFound) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE team_invitations SET status='cancelled' WHERE tenant_id=? AND target_user_id=? AND status='pending'`, tc.TenantID, userID); err != nil {
			return err
		}
		scopes, _ := json.Marshal(a.CommunityIDs)
		expires := time.Now().UTC().Add(7 * 24 * time.Hour).Format("2006-01-02 15:04:05.000000")
		_, err = tx.ExecContext(ctx, `INSERT INTO team_invitations (id,tenant_id,target_user_id,inviter_id,role,community_ids,status,expires_at,created_at) VALUES (?,?,?,?,?,?,'pending',?,?)`, id, tc.TenantID, userID, tc.ActorID, a.Role, string(scopes), expires, teamNow())
		if err != nil {
			return err
		}
		return teamEvent(ctx, tx, tc.TenantID, tc.ActorID, "invite", userID)
	})
	return id, err
}

func (s *Service) RespondTeamInvite(ctx context.Context, actor, id string, accept bool, admit ResourceAdmission) error {
	var tid string
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM team_invitations WHERE id=? AND target_user_id=?`, id, actor).Scan(&tid)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTeamNotFound
	}
	if err != nil {
		return err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid, ActorID: actor})
	return s.switchableTx(ctx, tid, func(tx *sql.Tx) error {
		var inviter, raw, status, expires string
		var a TeamAssignment
		err := tx.QueryRowContext(ctx, `SELECT inviter_id,role,community_ids,status,CAST(expires_at AS CHAR) FROM team_invitations WHERE tenant_id=? AND id=? AND target_user_id=?`, tid, id, actor).Scan(&inviter, &a.Role, &raw, &status, &expires)
		if err != nil {
			return err
		}
		if (accept && status == "accepted") || (!accept && status == "declined") {
			return nil
		}
		until, ok := parseDBTime(expires)
		if status != "pending" || !ok || !until.After(time.Now()) {
			return ErrTeamConflict
		}
		next := "declined"
		if accept {
			if err := requireTeamOwner(ctx, tx, tid, inviter); err != nil {
				return ErrTeamConflict
			}
			if err := json.Unmarshal([]byte(raw), &a.CommunityIDs); err != nil {
				return err
			}
			if err := a.validate(ctx, tx, tid); err != nil {
				return err
			}
			var prior string
			err := tx.QueryRowContext(ctx, `SELECT status FROM tenant_members WHERE tenant_id=? AND user_id=?`, tid, actor).Scan(&prior)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if prior == "active" {
				return ErrTeamConflict
			}
			if admit != nil {
				if err := admit(ctx, tx, "members"); err != nil {
					return err
				}
			}
			now := teamNow()
			if prior == "" {
				_, err = tx.ExecContext(ctx, `INSERT INTO tenant_members (tenant_id,user_id,role,status,created_at,updated_at) VALUES (?,?,?,'active',?,?)`, tid, actor, a.baseRole(), now, now)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE tenant_members SET role=?,status='active',updated_at=? WHERE tenant_id=? AND user_id=?`, a.baseRole(), now, tid, actor)
			}
			if err != nil {
				return err
			}
			if err := a.saveGrants(ctx, tx, tid, actor); err != nil {
				return err
			}
			next = "accepted"
		}
		if _, err = tx.ExecContext(ctx, `UPDATE team_invitations SET status=? WHERE tenant_id=? AND id=? AND target_user_id=?`, next, tid, id, actor); err != nil {
			return err
		}
		return teamEvent(ctx, tx, tid, actor, next, id)
	})
}

func (s *Service) CancelTeamInvite(ctx context.Context, id string) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	return s.switchableTx(ctx, tc.TenantID, func(tx *sql.Tx) error {
		if err := requireTeamOwner(ctx, tx, tc.TenantID, tc.ActorID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE team_invitations SET status='cancelled' WHERE tenant_id=? AND id=? AND status='pending'`, tc.TenantID, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrTeamNotFound
		}
		return teamEvent(ctx, tx, tc.TenantID, tc.ActorID, "cancel_invite", id)
	})
}

func (s *Service) ChangeTeamMember(ctx context.Context, target string, a *TeamAssignment, transfer bool) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	return s.switchableTx(ctx, tc.TenantID, func(tx *sql.Tx) error {
		if err := requireTeamOwner(ctx, tx, tc.TenantID, tc.ActorID); err != nil {
			return err
		}
		role, err := memberRole(ctx, tx, tc.TenantID, target)
		if err != nil {
			return err
		}
		if role == tenant.RoleTenantOwner || tc.ActorID == target {
			return ErrTeamDenied
		}
		now := teamNow()
		status := "active"
		action := "change_role"
		assignment := TeamAssignment{}
		switch {
		case transfer:
			assignment.Role = tenant.RoleTenantOwner
			if _, err := tx.ExecContext(ctx, `UPDATE tenant_members SET role=?,updated_at=? WHERE tenant_id=? AND user_id=?`, tenant.RoleTenantAdmin, now, tc.TenantID, tc.ActorID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE team_invitations SET status='cancelled' WHERE tenant_id=? AND inviter_id=? AND status='pending'`, tc.TenantID, tc.ActorID); err != nil {
				return err
			}
			action = "transfer"
		case a == nil:
			status = "removed"
			action = "remove"
			assignment.Role = role
			if _, err := tx.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at=? WHERE tenant_id=? AND user_id=? AND revoked_at IS NULL`, now, tc.TenantID, target); err != nil {
				return err
			}
		default:
			if err := a.validate(ctx, tx, tc.TenantID); err != nil {
				return err
			}
			assignment = *a
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tenant_members SET role=?,status=?,updated_at=? WHERE tenant_id=? AND user_id=?`, assignment.baseRole(), status, now, tc.TenantID, target); err != nil {
			return err
		}
		if err := assignment.saveGrants(ctx, tx, tc.TenantID, target); err != nil {
			return err
		}
		return teamEvent(ctx, tx, tc.TenantID, tc.ActorID, action, target)
	})
}

func (s *Service) SaveCommunity(ctx context.Context, id string, in CommunityEdit, admit ResourceAdmission) (string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return "", err
	}
	create := id == ""
	in.Name = strings.TrimSpace(in.Name)
	in.Slug = strings.ToLower(strings.TrimSpace(in.Slug))
	if in.Name == "" || utf8.RuneCountInString(in.Name) > 128 || (create && (!communitySlugRE.MatchString(in.Slug) || in.Slug == "default")) {
		return "", ErrTeamInput
	}
	if !slices.Contains([]string{"zh-CN", "zh-TW", "en-US", "ja-JP"}, in.Locale) || (in.Policy != tenant.AdminSyncModerator && in.Policy != tenant.AdminSyncStrictWebOnly) {
		return "", ErrTeamInput
	}
	if create {
		id = database.NewUUIDv7Hex()
	}
	err = s.switchableTx(ctx, tc.TenantID, func(tx *sql.Tx) error {
		role, err := memberRole(ctx, tx, tc.TenantID, tc.ActorID)
		if err != nil {
			return err
		}
		if role != tenant.RoleTenantOwner && role != tenant.RoleTenantAdmin {
			if create || role != tenant.RoleCommunityMember {
				return ErrTeamDenied
			}
			var grant string
			if err := tx.QueryRowContext(ctx, `SELECT role FROM team_community_grants WHERE tenant_id=? AND user_id=? AND community_id=?`, tc.TenantID, tc.ActorID, id).Scan(&grant); err != nil || grant != tenant.RoleCommunityAdmin {
				return ErrTeamDenied
			}
		}
		now := teamNow()
		if create {
			if admit != nil {
				if err := admit(ctx, tx, "communities"); err != nil {
					return err
				}
			}
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM communities WHERE tenant_id=? AND slug=?`, tc.TenantID, in.Slug).Scan(&count); err != nil {
				return err
			}
			if count > 0 {
				return ErrTeamConflict
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO communities (id,tenant_id,slug,name,locale,telegram_admin_sync_policy,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, id, tc.TenantID, in.Slug, in.Name, in.Locale, in.Policy, now, now)
		} else {
			var exists string
			err = tx.QueryRowContext(ctx, `SELECT id FROM communities WHERE tenant_id=? AND id=?`, tc.TenantID, id).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrTeamNotFound
			}
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE communities SET name=?,locale=?,telegram_admin_sync_policy=?,updated_at=? WHERE tenant_id=? AND id=?`, in.Name, in.Locale, in.Policy, now, tc.TenantID, id)
		}
		if err != nil {
			return err
		}
		return teamEvent(ctx, tx, tc.TenantID, tc.ActorID, "save_community", id)
	})
	return id, err
}

func (s *Service) TeamOverview(ctx context.Context) (TeamOverview, error) {
	tc, err := tenant.RequireContext(ctx)
	out := TeamOverview{Members: []TeamMember{}, Events: []TeamEvent{}}
	if err != nil {
		return out, err
	}
	err = s.switchableTx(ctx, tc.TenantID, func(tx *sql.Tx) error {
		if err := requireTeamOwner(ctx, tx, tc.TenantID, tc.ActorID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT u.id,u.username,u.display_name,m.role,g.community_id,g.role FROM tenant_members m JOIN platform_users u ON u.id=m.user_id
			LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.user_id=m.user_id WHERE m.tenant_id=? AND m.status='active' ORDER BY m.created_at,u.id,g.community_id`, tc.TenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m TeamMember
			var cid, role sql.NullString
			if err := rows.Scan(&m.UserID, &m.Username, &m.DisplayName, &m.Role, &cid, &role); err != nil {
				return err
			}
			if role.Valid {
				m.Role = role.String
			}
			n := len(out.Members)
			if n == 0 || out.Members[n-1].UserID != m.UserID {
				m.CommunityIDs = []string{}
				out.Members = append(out.Members, m)
			}
			if cid.Valid {
				idx := len(out.Members) - 1
				out.Members[idx].CommunityIDs = append(out.Members[idx].CommunityIDs, cid.String)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		events, err := tx.QueryContext(ctx, `SELECT id,actor_id,action,target_id,CAST(created_at AS CHAR) FROM team_audit_events WHERE tenant_id=? ORDER BY id DESC LIMIT 30`, tc.TenantID)
		if err != nil {
			return err
		}
		defer events.Close()
		for events.Next() {
			var e TeamEvent
			if err := events.Scan(&e.ID, &e.ActorID, &e.Action, &e.TargetID, &e.CreatedAt); err != nil {
				return err
			}
			out.Events = append(out.Events, e)
		}
		return events.Err()
	})
	if err != nil {
		return out, err
	}
	out.Invitations, err = s.TeamInvites(ctx, tc.ActorID, tc.TenantID)
	return out, err
}

// SwitchTenant rotates both tokens in the same transaction that consumes the old session.
func (s *Service) SwitchTenant(ctx context.Context, access, target, ip, agent string) (*SessionTokens, error) {
	if !teamIDRE.MatchString(target) || access == "" {
		return nil, ErrTeamInput
	}
	hash := sha256Hex(access)
	source, err := s.tenantOfAccess(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTeamDenied
	}
	if err != nil {
		return nil, err
	}
	tx, err := s.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Lock both tenants before reading the session. Opposite switches use the
	// same order and a concurrent erasure cannot revoke membership mid-switch.
	tenants := []string{source, target}
	slices.Sort(tenants)
	for _, tid := range slices.Compact(tenants) {
		err := s.lockTenantStatus(ctx, tx, tid, true)
		if errors.Is(err, sql.ErrNoRows) {
			if tid == target {
				return nil, ErrTeamNotFound
			}
			return nil, ErrTeamDenied
		}
		if err != nil {
			return nil, err
		}
	}
	var sid, role string
	var p Principal
	err = tx.QueryRowContext(ctx, s.locked(`SELECT s.id,u.id,u.username,u.display_name,u.locale,u.is_platform_owner,m.role FROM auth_sessions s
		JOIN platform_users u ON u.id=s.user_id JOIN tenant_members source ON source.tenant_id=s.tenant_id AND source.user_id=s.user_id
		JOIN tenant_members m ON m.user_id=s.user_id AND m.tenant_id=?
		WHERE s.access_hash=? AND s.tenant_id=? AND s.revoked_at IS NULL AND s.access_until>?
		AND u.status='active' AND source.status='active' AND m.status='active'`),
		target, hash, source, teamNow()).Scan(&sid, &p.UserID, &p.Username, &p.DisplayName, &p.Locale, &p.IsPlatformOwner, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTeamDenied
	}
	if err != nil {
		return nil, err
	}
	p.TenantID = target
	p.Roles = buildRoles(role, p.IsPlatformOwner)
	res, err := tx.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, teamNow(), sid)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, ErrSessionInvalid
	}
	tokens, err := issueSessionWith(ctx, tx, p, ip, agent)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return tokens, nil
}
