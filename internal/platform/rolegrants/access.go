// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package rolegrants

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Every decision revalidates the active membership and its revision. Rejoining
// or changing the underlying team assignment cannot resurrect an old grant.
const effectiveFrom = ` FROM business_role_grants g
 JOIN business_roles r ON r.tenant_id=g.tenant_id AND r.id=g.role_id AND r.enabled=TRUE
 JOIN tenants t ON t.id=g.tenant_id AND t.status='active'
 JOIN tenant_members m ON m.tenant_id=g.tenant_id AND m.user_id=g.user_id AND m.status='active' AND m.updated_at=g.member_stamp
 JOIN platform_users u ON u.id=m.user_id AND u.status='active'
 JOIN communities c ON c.tenant_id=g.tenant_id AND c.id=?
 WHERE g.tenant_id=? AND g.user_id=? AND g.enabled=TRUE AND (g.expires_at_ms=0 OR g.expires_at_ms>` + dbMillis + `)
 AND (g.community_id='' OR g.community_id=c.id)
 AND (m.role<>'community_member' OR EXISTS(SELECT 1 FROM team_community_grants cg WHERE cg.tenant_id=m.tenant_id AND cg.user_id=m.user_id AND cg.community_id=c.id))`

type rowQuery func(context.Context, string, ...any) (*sql.Row, error)

func allowed(ctx context.Context, cid, perm string, fn rowQuery, lock bool) (bool, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil || !validID(cid) || !validID(tc.ActorID) || !slices.Contains(catalog, perm) {
		return false, nil
	}
	q := "SELECT g.id" + effectiveFrom + " AND JSON_CONTAINS(r.permissions,JSON_QUOTE(?)) ORDER BY g.id LIMIT 1"
	if lock {
		q += " FOR SHARE"
	}
	row, e := fn(ctx, q, cid, tc.TenantID, tc.ActorID, perm)
	if e != nil {
		return false, e
	}
	var id string
	e = row.Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	return e == nil, e
}
func (s *Store) Allowed(ctx context.Context, cid, perm string) (bool, error) {
	if s == nil {
		return false, nil
	}
	return allowed(ctx, cid, perm, s.db.Scoped().QueryRowContext, false)
}
func (s *Store) InTenantTx(ctx context.Context, tx *database.TenantTx, cid, perm string, write bool) (bool, error) {
	if s == nil {
		return false, nil
	}
	return allowed(ctx, cid, perm, tx.QueryRowContext, write)
}
func (s *Store) InSQLTx(ctx context.Context, tx *sql.Tx, cid, perm string) (bool, error) {
	if s == nil {
		return false, nil
	}
	return allowed(ctx, cid, perm, func(ctx context.Context, q string, args ...any) (*sql.Row, error) {
		return tx.QueryRowContext(ctx, q, args...), nil
	}, true)
}
func (s *Store) Effective(ctx context.Context, cid string) ([]string, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil || !validID(tc.ActorID) || !validID(cid) {
		return nil, ErrDenied
	}
	rows, e := s.db.Scoped().QueryContext(ctx, "SELECT r.permissions"+effectiveFrom, cid, tc.TenantID, tc.ActorID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var b []byte
		var list []string
		if e := rows.Scan(&b); e != nil {
			return nil, e
		}
		if e := json.Unmarshal(b, &list); e != nil {
			return nil, e
		}
		for _, v := range list {
			if slices.Contains(catalog, v) && !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
	}
	slices.Sort(out)
	return out, rows.Err()
}
func (s *Store) Overview(ctx context.Context) (Overview, error) {
	out := Overview{Catalog: slices.Clone(catalog), Roles: []Role{}, Grants: []Grant{}, Events: []Event{}}
	e := s.owner(ctx, false, func(tx *sql.Tx, tc tenant.Context) error {
		rows, e := tx.QueryContext(ctx, `SELECT id,name,permissions,enabled,version FROM business_roles WHERE tenant_id=? ORDER BY enabled DESC,name,id`, tc.TenantID)
		if e != nil {
			return e
		}
		for rows.Next() {
			var r Role
			var b []byte
			if err := rows.Scan(&r.ID, &r.Name, &b, &r.Enabled, &r.Version); err != nil {
				rows.Close()
				return err
			}
			if err := json.Unmarshal(b, &r.Permissions); err != nil {
				rows.Close()
				return err
			}
			out.Roles = append(out.Roles, r)
		}
		if e = errors.Join(rows.Err(), rows.Close()); e != nil {
			return e
		}
		rows, e = tx.QueryContext(ctx, `SELECT g.id,g.role_id,g.user_id,g.community_id,g.expires_at_ms,g.version,CASE WHEN g.enabled=FALSE OR r.enabled=FALSE THEN 'revoked'
  WHEN m.updated_at<>g.member_stamp OR m.status<>'active' THEN 'membership_changed'
  WHEN g.expires_at_ms>0 AND g.expires_at_ms<=`+dbMillis+` THEN 'expired' ELSE 'active' END
  FROM business_role_grants g JOIN tenant_members m ON m.tenant_id=g.tenant_id AND m.user_id=g.user_id
  JOIN business_roles r ON r.tenant_id=g.tenant_id AND r.id=g.role_id WHERE g.tenant_id=? ORDER BY g.id DESC`, tc.TenantID)
		if e != nil {
			return e
		}
		for rows.Next() {
			var g Grant
			if e := rows.Scan(&g.ID, &g.RoleID, &g.UserID, &g.CommunityID, &g.Expires, &g.Version, &g.State); e != nil {
				rows.Close()
				return e
			}
			out.Grants = append(out.Grants, g)
		}
		if e = errors.Join(rows.Err(), rows.Close()); e != nil {
			return e
		}
		rows, e = tx.QueryContext(ctx, `SELECT id,actor_id,action,role_id,grant_id,subject_id,community_id,details,at_ms FROM business_role_audit WHERE tenant_id=? ORDER BY id DESC LIMIT 100`, tc.TenantID)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var v Event
			var b []byte
			if e := rows.Scan(&v.ID, &v.Actor, &v.Action, &v.Role, &v.Grant, &v.Subject, &v.Community, &b, &v.At); e != nil {
				return e
			}
			v.Details = b
			out.Events = append(out.Events, v)
		}
		return rows.Err()
	})
	return out, e
}
