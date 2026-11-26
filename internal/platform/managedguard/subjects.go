// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package managedguard

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/guardstate"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var ErrSubjectAccess = errors.New("guard subject scope denied")

const Block = "block"
const Exempt = "exempt"

type SubjectPage struct {
	Users   []string `json:"users"`
	Next    string   `json:"next,omitempty"`
	CanEdit bool     `json:"can_edit"`
}
type listTables struct {
	block, exempt string
	bridge        bool
}

func subjectTables(ctx context.Context, tx *database.TenantTx, tid string) (t listTables, e error) {
	t = listTables{block: guardstate.Blocks.Table, exempt: guardstate.Exemptions.Table}
	if tid != tenant.DefaultTenantID {
		return
	}
	r, e := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM guard_legacy_namespaces WHERE tenant_id=?`, tid)
	if e != nil {
		return t, e
	}
	var exists int
	if e = r.Scan(&exists); e != nil {
		return t, e
	}
	if exists != 0 {
		t = listTables{guardstate.Blocks.ReadTable(true), guardstate.Exemptions.ReadTable(true), true}
	}
	return t, nil
}
func (s *Store) classifySubject(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, user int64, hold bool) (string, error) {
	t, e := subjectTables(ctx, tx, chat.TenantID)
	if e != nil {
		return "", e
	}
	lookup := func(record guardstate.Record, key string, args ...any) (bool, error) {
		exists := func(table, filter string) (bool, error) {
			q := "SELECT 1 FROM " + table + " WHERE tenant_id=? AND " + key + filter
			if hold && s.dialect == database.DialectMySQL {
				q += " FOR SHARE"
			}
			r, e := tx.QueryRowContext(ctx, q, append([]any{chat.TenantID}, args...)...)
			if e != nil {
				return false, e
			}
			var one int
			e = r.Scan(&one)
			if errors.Is(e, sql.ErrNoRows) {
				return false, nil
			}
			return e == nil, e
		}
		if t.bridge {
			found, e := exists(record.Legacy, "")
			if e != nil || found {
				return found, e
			}
			return exists(record.Table, " AND legacy_mirrored=FALSE")
		}
		return exists(record.Table, "")
	}
	exempt, e := lookup(guardstate.Exemptions, "chat_id=? AND user_id=?", chat.TelegramChatID, user)
	if e != nil || exempt {
		return Exempt, e
	}
	blocked, e := lookup(guardstate.Blocks, "user_id=?", user)
	if e != nil {
		return "", e
	}
	if blocked {
		return Block, nil
	}
	return "", nil
}
func (s *Store) subjectRole(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, kind string, write bool) (bool, error) {
	if kind != Block && kind != Exempt {
		return false, ErrPolicy
	}
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return false, e
	}
	query := `SELECT m.role,COALESCE(g.role,'') FROM tenant_members m JOIN platform_users u ON u.id=m.user_id AND u.status='active'
 LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.community_id=? AND g.user_id=m.user_id
 WHERE m.tenant_id=? AND m.user_id=? AND m.status='active'`
	if write && s.dialect == database.DialectMySQL {
		query += " FOR UPDATE"
	}
	r, e := tx.QueryRowContext(ctx, query, chat.CommunityID, chat.TenantID, tc.ActorID)
	if e != nil {
		return false, e
	}
	var role, grant string
	e = r.Scan(&role, &grant)
	if errors.Is(e, sql.ErrNoRows) {
		return false, ErrSubjectAccess
	}
	if e != nil {
		return false, e
	}
	if role == tenant.RoleTenantOwner || role == tenant.RoleTenantAdmin {
		return true, nil
	}
	if kind == Exempt && role == tenant.RoleCommunityMember {
		if grant == tenant.RoleCommunityAdmin {
			return true, nil
		}
		if grant == tenant.RoleModerator && !write {
			return false, nil
		}
	}
	return false, ErrSubjectAccess
}
func (s *Store) Subjects(ctx context.Context, chat tenant.ManagedChat, kind string, after int64) (out SubjectPage, e error) {
	if e = scope(ctx, chat); e != nil {
		return
	}
	if after < 0 {
		return out, ErrPolicy
	}
	out.Users = []string{}
	e = s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if e := s.lock(ctx, tx, chat); e != nil {
			return e
		}
		can, e := s.subjectRole(ctx, tx, chat, kind, false)
		if e != nil {
			return e
		}
		out.CanEdit = can
		t, e := subjectTables(ctx, tx, chat.TenantID)
		if e != nil {
			return e
		}
		q := "SELECT user_id FROM " + t.block + " WHERE tenant_id=? AND user_id>?"
		args := []any{chat.TenantID, after}
		if kind == Exempt {
			q = "SELECT user_id FROM " + t.exempt + " WHERE tenant_id=? AND chat_id=? AND user_id>?"
			args = []any{chat.TenantID, chat.TelegramChatID, after}
		}
		rows, e := tx.QueryContext(ctx, q+" ORDER BY user_id LIMIT 51", args...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if e = rows.Scan(&id); e != nil {
				return e
			}
			if len(out.Users) == 50 {
				out.Next = out.Users[49]
				break
			}
			out.Users = append(out.Users, strconv.FormatInt(id, 10))
		}
		return rows.Err()
	})
	return
}
func (s *Store) SetSubject(ctx context.Context, chat tenant.ManagedChat, kind string, user int64, enabled bool) error {
	if e := scope(ctx, chat); e != nil {
		return e
	}
	if user <= 0 || user > 1<<52 {
		return ErrPolicy
	}
	return s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if e := s.lock(ctx, tx, chat); e != nil {
			return e
		}
		if _, e := s.subjectRole(ctx, tx, chat, kind, true); e != nil {
			return e
		}
		tables, e := subjectTables(ctx, tx, chat.TenantID)
		if e != nil {
			return e
		}
		tc, _ := tenant.FromContext(ctx)
		sc := guardstate.Scope{Tenant: chat.TenantID, Community: chat.CommunityID}
		record := guardstate.Blocks
		where := "user_id=?"
		args := []any{user}
		if kind == Exempt {
			record = guardstate.Exemptions
			where = "chat_id=? AND user_id=?"
			args = []any{chat.TelegramChatID, user}
		}
		action := "remove"
		if enabled {
			action = "add"
			stamp := s.now().UTC()
			switch kind {
			case Block:
				e = sc.Put(ctx, tx, record, tables.bridge, "user_id,source_chat_id,case_id,payload,reviewer_actor,first_seen_at,last_seen_at", "reviewer_actor=VALUES(reviewer_actor),last_seen_at=VALUES(last_seen_at)", user, chat.TelegramChatID, database.NewUUIDv7Hex(), "{}", tc.ActorID, stamp, stamp)
			case Exempt:
				e = sc.Put(ctx, tx, record, tables.bridge, "chat_id,user_id,reviewer_actor,created_at", "reviewer_actor=VALUES(reviewer_actor)", chat.TelegramChatID, user, tc.ActorID, stamp)
			}
		} else {
			_, e = sc.Change(ctx, tx, record, tables.bridge, "", nil, where, args...)
		}
		if e != nil {
			return e
		}
		policy, e := readPolicy(ctx, tx, chat)
		if e != nil {
			return e
		}
		if policy.Revision == 0 {
			_, e = tx.ExecContext(ctx, `INSERT INTO managed_guard_policies(tenant_id,community_id,managed_chat_id,revision,enabled_since,mode,rules_json) VALUES(?,?,?,1,0,'off','[]')`, chat.TenantID, chat.CommunityID, chat.ID)
			if e != nil {
				return e
			}
			policy.Revision = 1
		}
		return s.audit(ctx, tx, chat, "subject."+kind+"."+action, strconv.FormatInt(user, 10), policy.Revision)
	})
}
