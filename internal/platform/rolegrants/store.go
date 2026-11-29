// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package rolegrants delegates explicit business operations to active members.
// Standard roles, ownership and sensitive privileges stay with their owning domains.
package rolegrants

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	WikiEdit       = "wiki.draft.edit"
	WikiReview     = "wiki.draft.review"
	MediaRead      = "community.media.read"
	MediaUpload    = "community.media.upload"
	ContentPublish = "content.publish"
	ContentReview  = "content.review"
)

var catalog = []string{WikiEdit, WikiReview, MediaRead, MediaUpload, ContentPublish, ContentReview}
var (
	ErrDenied   = errors.New("business role owner or membership required")
	ErrInput    = errors.New("invalid business role or grant")
	ErrConflict = errors.New("business role or grant changed")
	ErrMissing  = errors.New("business role or grant missing")
)

type Store struct{ db *database.PlatformDB }

func New(db *database.PlatformDB) *Store { return &Store{db: db} }

type Role struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Permissions []string `json:"permissions"`
	Enabled     bool     `json:"enabled"`
	Version     int64    `json:"version"`
}
type Grant struct {
	ID          string `json:"id"`
	RoleID      string `json:"role_id"`
	UserID      string `json:"user_id"`
	CommunityID string `json:"community_id"`
	Expires     int64  `json:"expires_at_ms"`
	Version     int64  `json:"version"`
	State       string `json:"state"`
}
type Event struct {
	ID        string          `json:"id"`
	Actor     string          `json:"actor_id"`
	Action    string          `json:"action"`
	Role      string          `json:"role_id"`
	Grant     string          `json:"grant_id"`
	Subject   string          `json:"user_id"`
	Community string          `json:"community_id"`
	Details   json.RawMessage `json:"details"`
	At        int64           `json:"at_ms"`
}
type Overview struct {
	Catalog []string `json:"catalog"`
	Roles   []Role   `json:"roles"`
	Grants  []Grant  `json:"grants"`
	Events  []Event  `json:"events"`
}
type Definition struct {
	Name        string   `json:"name"`
	Permissions []string `json:"permissions"`
	Version     int64    `json:"version"`
}
type Assignment struct {
	Role      string `json:"role_id"`
	Subject   string `json:"user_id"`
	Community string `json:"community_id"`
	Expires   int64  `json:"expires_at_ms"`
	Version   int64  `json:"version"`
}

const dbMillis = "CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED)"

func (s *Store) owner(ctx context.Context, write bool, fn func(*sql.Tx, tenant.Context) error) error {
	tc, e := tenant.RequireContext(ctx)
	if e != nil || tc.ActorID == "" {
		return ErrDenied
	}
	opts := &sql.TxOptions{ReadOnly: !write}
	tx, e := s.db.Raw().BeginTx(ctx, opts)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	q := `SELECT m.role FROM tenants t JOIN tenant_members m ON m.tenant_id=t.id JOIN platform_users u ON u.id=m.user_id
 WHERE t.id=? AND m.tenant_id=? AND m.user_id=? AND t.status='active' AND m.status='active' AND u.status='active'`
	if write {
		q += " FOR UPDATE"
	}
	var role string
	e = tx.QueryRowContext(ctx, q, tc.TenantID, tc.TenantID, tc.ActorID).Scan(&role)
	if errors.Is(e, sql.ErrNoRows) || e == nil && role != tenant.RoleTenantOwner {
		return ErrDenied
	}
	if e != nil {
		return e
	}
	if e = fn(tx, tc); e != nil {
		return e
	}
	return tx.Commit()
}
func audit(ctx context.Context, tx *sql.Tx, tc tenant.Context, action, role, grant, target, cid string, details any) error {
	raw, e := json.Marshal(details)
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO business_role_audit(id,tenant_id,actor_id,action,role_id,grant_id,subject_id,community_id,details,at_ms) VALUES(?,?,?,?,?,?,?,?,?,`+dbMillis+")", database.NewUUIDv7Hex(), tc.TenantID, tc.ActorID, action, role, grant, target, cid, string(raw))
	return e
}
func validID(id string) bool { return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == "" }
func changed(r sql.Result, e error) error {
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}
func (s *Store) Save(ctx context.Context, id string, input Definition) (Role, error) {
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" || utf8.RuneCountInString(input.Name) > 80 || !utf8.ValidString(input.Name) || len(input.Permissions) == 0 || len(input.Permissions) > len(catalog) || id != "" && !validID(id) || (id == "") != (input.Version == 0) {
		return Role{}, ErrInput
	}
	perms := slices.Clone(input.Permissions)
	slices.Sort(perms)
	for i, p := range perms {
		if !slices.Contains(catalog, p) || i > 0 && p == perms[i-1] {
			return Role{}, ErrInput
		}
	}
	raw, _ := json.Marshal(perms)
	err := s.owner(ctx, true, func(tx *sql.Tx, tc tenant.Context) error {
		var e error
		var duplicates int
		if e := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM business_roles WHERE tenant_id=? AND id<>? AND enabled=TRUE AND name=?`, tc.TenantID, id, input.Name).Scan(&duplicates); e != nil {
			return e
		}
		if duplicates != 0 {
			return ErrConflict
		}
		action := "role.update"
		if id == "" {
			id = database.NewUUIDv7Hex()
			action = "role.create"
			_, e = tx.ExecContext(ctx, `INSERT INTO business_roles(id,tenant_id,name,permissions) VALUES(?,?,?,?)`, id, tc.TenantID, input.Name, string(raw))
		} else {
			e = changed(tx.ExecContext(ctx, `UPDATE business_roles SET name=?,permissions=?,version=version+1 WHERE tenant_id=? AND id=? AND enabled=TRUE AND version=?`, input.Name, string(raw), tc.TenantID, id, input.Version))
		}
		if e != nil {
			return e
		}
		return audit(ctx, tx, tc, action, id, "", "", "", map[string]any{"name": input.Name, "permissions": perms, "version": input.Version + 1})
	})
	return Role{ID: id, Name: input.Name, Permissions: perms, Enabled: true, Version: input.Version + 1}, err
}
func (s *Store) Disable(ctx context.Context, id string, version int64) error {
	if !validID(id) || version < 1 {
		return ErrInput
	}
	return s.owner(ctx, true, func(tx *sql.Tx, tc tenant.Context) error {
		if e := changed(tx.ExecContext(ctx, `UPDATE business_roles SET enabled=FALSE,version=version+1 WHERE tenant_id=? AND id=? AND version=? AND enabled=TRUE`, tc.TenantID, id, version)); e != nil {
			return e
		}
		return audit(ctx, tx, tc, "role.disable", id, "", "", "", map[string]int64{"version": version + 1})
	})
}
func (s *Store) Assign(ctx context.Context, in Assignment) (Grant, error) {
	if !validID(in.Role) || !validID(in.Subject) || in.Community != "" && !validID(in.Community) || in.Expires < 0 || in.Expires > 253402300799999 || in.Version < 0 {
		return Grant{}, ErrInput
	}
	g := Grant{RoleID: in.Role, UserID: in.Subject, CommunityID: in.Community, Expires: in.Expires, Version: in.Version + 1, State: "active"}
	err := s.owner(ctx, true, func(tx *sql.Tx, tc tenant.Context) error {
		var now int64
		var stamp string
		var role string
		err := tx.QueryRowContext(ctx, `SELECT `+dbMillis+`,CAST(m.updated_at AS CHAR),m.role FROM tenant_members m JOIN platform_users u ON u.id=m.user_id AND u.status='active'
   JOIN business_roles r ON r.tenant_id=m.tenant_id AND r.id=? AND r.enabled=TRUE
   WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' FOR UPDATE`, in.Role, tc.TenantID, in.Subject).Scan(&now, &stamp, &role)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMissing
		}
		if err != nil {
			return err
		}
		if in.Expires != 0 && in.Expires <= now {
			return ErrInput
		}
		if in.Community != "" {
			var count int
			err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM communities c WHERE c.tenant_id=? AND c.id=? AND (?<>'community_member' OR EXISTS(SELECT 1 FROM team_community_grants cg WHERE cg.tenant_id=c.tenant_id AND cg.community_id=c.id AND cg.user_id=?))`, tc.TenantID, in.Community, role, in.Subject).Scan(&count)
			if err != nil {
				return err
			}
			if count == 0 {
				return ErrMissing
			}
		}
		err = tx.QueryRowContext(ctx, `SELECT id FROM business_role_grants WHERE tenant_id=? AND role_id=? AND user_id=? AND community_id=? FOR UPDATE`, tc.TenantID, in.Role, in.Subject, in.Community).Scan(&g.ID)
		if errors.Is(err, sql.ErrNoRows) {
			if in.Version != 0 {
				return ErrConflict
			}
			g.ID = database.NewUUIDv7Hex()
			_, err = tx.ExecContext(ctx, `INSERT INTO business_role_grants(id,tenant_id,role_id,user_id,community_id,expires_at_ms,member_stamp) VALUES(?,?,?,?,?,?,?)`, g.ID, tc.TenantID, in.Role, in.Subject, in.Community, in.Expires, stamp)
		} else if err == nil {
			err = changed(tx.ExecContext(ctx, `UPDATE business_role_grants SET enabled=TRUE,expires_at_ms=?,member_stamp=?,version=version+1 WHERE tenant_id=? AND id=? AND version=?`, in.Expires, stamp, tc.TenantID, g.ID, in.Version))
		}
		if err != nil {
			return err
		}
		return audit(ctx, tx, tc, "grant.assign", in.Role, g.ID, in.Subject, in.Community, map[string]int64{"expires_at_ms": in.Expires, "version": g.Version})
	})
	return g, err
}
func (s *Store) Revoke(ctx context.Context, id string, version int64) error {
	if !validID(id) || version < 1 {
		return ErrInput
	}
	return s.owner(ctx, true, func(tx *sql.Tx, tc tenant.Context) error {
		var role, subject, cid string
		e := tx.QueryRowContext(ctx, `SELECT role_id,user_id,community_id FROM business_role_grants WHERE tenant_id=? AND id=? FOR UPDATE`, tc.TenantID, id).Scan(&role, &subject, &cid)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrMissing
		}
		if e != nil {
			return e
		}
		if e := changed(tx.ExecContext(ctx, `UPDATE business_role_grants SET enabled=FALSE,version=version+1 WHERE tenant_id=? AND id=? AND enabled=TRUE AND version=?`, tc.TenantID, id, version)); e != nil {
			return e
		}
		return audit(ctx, tx, tc, "grant.revoke", role, id, subject, cid, map[string]int64{"version": version + 1})
	})
}
