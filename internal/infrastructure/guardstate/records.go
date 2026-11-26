// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package guardstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type Record struct {
	Table, Legacy, Columns, Key string
	Community                   bool
}

var (
	Blocks     = Record{Table: "guard_subject_blocks", Legacy: "moderation_blacklist", Columns: "user_id,source_chat_id,case_id,payload,reviewer_id,reviewer_actor,first_seen_at,last_seen_at,status", Key: "user_id"}
	Exemptions = Record{Table: "guard_chat_exemptions", Legacy: "moderation_whitelist", Columns: "chat_id,user_id,reviewer_id,reviewer_actor,created_at", Key: "chat_id,user_id"}
	Drafts     = Record{Table: "guard_appeal_drafts", Legacy: "moderation_appeal_inputs", Columns: "actor_id,token,appeal_id,mode,payload,updated_at", Key: "actor_id", Community: true}
	Presence   = Record{Table: "guard_verifier_presence", Legacy: "moderation_verification_assistants", Columns: "username,bot_id,seen_at", Key: "username"}
)

type Scope struct{ Tenant, Community string }

// ReadTable also retains default-tenant rows created on a hosted installation
// before the original Guard was attached. An older release may have deleted
// its own mirrored rows, so those are read only from its authoritative table.
func (r Record) ReadTable(bridge bool) string {
	if !bridge {
		return r.Table
	}
	cols := strings.Split(r.Columns, ",")
	project := func(alias string) string {
		return alias + "." + strings.Join(append([]string{"tenant_id"}, cols...), ","+alias+".")
	}
	var keys []string
	for _, key := range strings.Split(r.Key, ",") {
		keys = append(keys, "o."+key+"=n."+key)
	}
	return "(SELECT " + project("o") + " FROM " + r.Legacy + " o WHERE o.tenant_id='" + tenant.DefaultTenantID + "' UNION ALL SELECT " + project("n") + " FROM " + r.Table + " n WHERE n.tenant_id='" + tenant.DefaultTenantID + "' AND n.legacy_mirrored=FALSE AND NOT EXISTS(SELECT 1 FROM " + r.Legacy + " o WHERE o.tenant_id=n.tenant_id AND " + strings.Join(keys, " AND ") + ")) guard_records"
}

func Original() Scope { return Scope{tenant.DefaultTenantID, tenant.DefaultCommunityID} }

// FromLegacyContext is used only by the original bot, whose unscoped jobs belong to its original deployment.
func FromLegacyContext(ctx context.Context) Scope {
	if tc, ok := tenant.FromContext(ctx); ok {
		if tc.TenantID == tenant.DefaultTenantID && tc.CommunityID == "" {
			return Original()
		}
		return Scope{tc.TenantID, tc.CommunityID}
	}
	return Original()
}
func (s Scope) OriginalFor(r Record) bool {
	return s.Tenant == tenant.DefaultTenantID && (!r.Community || s.Community == tenant.DefaultCommunityID)
}
func (s Scope) prefix(r Record, legacy bool) ([]string, []any) {
	cols := []string{"tenant_id"}
	args := []any{s.Tenant}
	if r.Community && !legacy {
		cols = append(cols, "community_id")
		args = append(args, s.Community)
	}
	return cols, args
}
func (s Scope) Where(r Record, legacy bool) (string, []any) {
	cols, args := s.prefix(r, legacy)
	return strings.Join(cols, "=? AND ") + "=?", args
}

type Executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Put and Change are called within the caller's transaction. An original installation
// writes its compatibility table first, so old releases keep their existing data after rollback.
func (s Scope) Put(ctx context.Context, tx Executor, r Record, bridge bool, columns, update string, values ...any) error {
	if s.Tenant == "" || r.Community && s.Community == "" {
		return tenant.ErrMissingTenantContext
	}
	write := func(name string, legacy bool) error {
		cols, args := s.prefix(r, legacy)
		updateClause := update
		if !legacy && bridge && s.OriginalFor(r) {
			cols = append(cols, "legacy_mirrored")
			args = append(args, true)
			updateClause += ",legacy_mirrored=TRUE"
		}
		if legacy {
			updateClause = "tenant_id=IF(tenant_id=VALUES(tenant_id),tenant_id,NULL)," + updateClause
		}
		args = append(args, values...)
		query := "INSERT INTO " + name + " (" + strings.Join(cols, ",") + "," + columns + ") VALUES (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ") ON DUPLICATE KEY UPDATE " + updateClause
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}
	if bridge && s.OriginalFor(r) {
		if e := write(r.Legacy, true); e != nil {
			return e
		}
	}
	return write(r.Table, false)
}
func (s Scope) Change(ctx context.Context, tx Executor, r Record, bridge bool, set string, setArgs []any, where string, keyArgs ...any) (int64, error) {
	if s.Tenant == "" || r.Community && s.Community == "" {
		return 0, tenant.ErrMissingTenantContext
	}
	change := func(name string, legacy bool) (int64, error) {
		clause, prefix := s.Where(r, legacy)
		sqlText := "DELETE FROM " + name
		if set != "" {
			sqlText = "UPDATE " + name + " SET " + set
		}
		args := append([]any(nil), setArgs...)
		args = append(args, prefix...)
		args = append(args, keyArgs...)
		res, err := tx.ExecContext(ctx, sqlText+" WHERE "+clause+" AND "+where, args...)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	var old int64
	if bridge && s.OriginalFor(r) {
		var e error
		old, e = change(r.Legacy, true)
		if e != nil {
			return 0, e
		}
	}
	n, e := change(r.Table, false)
	return max(old, n), e
}

// Import copies existing rows in bounded transactions without changing their primary keys.
// The original table is locked before its mirror, in the same order as live writes.
func Import(ctx context.Context, db *sql.DB) (int, error) {
	total := 0
	for _, record := range []Record{Blocks, Exemptions, Drafts, Presence} {
		keys := strings.Split(record.Key, ",")
		for {
			var next []any
			tx, e := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if e != nil {
				return total, e
			}
			imported, e := func() (int, error) {
				_, e := tx.ExecContext(ctx, `INSERT INTO guard_state_progress(tenant_id,source_table) VALUES(?,?) ON DUPLICATE KEY UPDATE last_key=last_key`, tenant.DefaultTenantID, record.Table)
				if e != nil {
					return 0, e
				}
				var encoded string
				if e = tx.QueryRowContext(ctx, `SELECT last_key FROM guard_state_progress WHERE tenant_id=? AND source_table=? FOR UPDATE`, tenant.DefaultTenantID, record.Table).Scan(&encoded); e != nil {
					return 0, e
				}
				var parts []string
				if e = json.Unmarshal([]byte(encoded), &parts); e != nil {
					return 0, e
				}
				if len(parts) != 0 && len(parts) != len(keys) {
					return 0, errors.New("invalid Guard backfill cursor")
				}
				var cursor []any
				for i, part := range parts {
					if keys[i] == "username" {
						cursor = append(cursor, part)
					} else {
						v, e := strconv.ParseInt(part, 10, 64)
						if e != nil {
							return 0, e
						}
						cursor = append(cursor, v)
					}
				}
				where := "tenant_id=?"
				args := []any{tenant.DefaultTenantID}
				if len(cursor) > 0 {
					where += " AND (" + record.Key + ") > (" + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + ")"
					args = append(args, cursor...)
				}
				rows, e := tx.QueryContext(ctx, "SELECT "+record.Columns+" FROM "+record.Legacy+" WHERE "+where+" ORDER BY "+record.Key+" LIMIT 64 FOR SHARE", args...)
				if e != nil {
					return 0, e
				}
				cols := strings.Split(record.Columns, ",")
				var page [][]any
				for rows.Next() {
					values := make([]any, len(cols))
					ptrs := make([]any, len(cols))
					for i := range values {
						ptrs[i] = &values[i]
					}
					if e := rows.Scan(ptrs...); e != nil {
						rows.Close()
						return 0, e
					}
					page = append(page, values)
				}
				if e = errors.Join(rows.Err(), rows.Close()); e != nil {
					return 0, e
				}
				var update []string
				for _, col := range cols[len(keys):] {
					update = append(update, col+"=VALUES("+col+")")
				}
				for _, values := range page {
					if e = Original().Put(ctx, tx, record, false, record.Columns+",legacy_mirrored", strings.Join(update, ",")+",legacy_mirrored=TRUE", append(append([]any(nil), values...), true)...); e != nil {
						return 0, e
					}
				}
				if len(page) == 64 {
					next = append([]any(nil), page[len(page)-1][:len(keys)]...)
				}
				parts = make([]string, 0, len(next))
				for _, v := range next {
					if b, ok := v.([]byte); ok {
						parts = append(parts, string(b))
					} else {
						parts = append(parts, fmt.Sprint(v))
					}
				}
				resume, e := json.Marshal(parts)
				if e != nil {
					return 0, e
				}
				if _, e = tx.ExecContext(ctx, `UPDATE guard_state_progress SET last_key=? WHERE tenant_id=? AND source_table=?`, string(resume), tenant.DefaultTenantID, record.Table); e != nil {
					return 0, e
				}
				return len(page), nil
			}()
			if e != nil {
				tx.Rollback()
				return total, e
			}
			if e = tx.Commit(); e != nil {
				return total, e
			}
			total += imported
			if len(next) == 0 {
				break
			}
		}
		// A rollback can remove original rows while the compatibility mirror is offline.
		// Only previously mirrored rows in the original namespace are eligible for pruning.
		conditions, bind := Original().Where(record, false)
		links := []string{"source.tenant_id=" + record.Table + ".tenant_id"}
		for _, k := range keys {
			links = append(links, "source."+k+"="+record.Table+"."+k)
		}
		prune := "DELETE FROM " + record.Table + " WHERE " + conditions + " AND legacy_mirrored=TRUE AND NOT EXISTS(SELECT 1 FROM " + record.Legacy + " source WHERE " + strings.Join(links, " AND ") + ") LIMIT 64"
		for {
			res, e := db.ExecContext(ctx, prune, bind...)
			if e != nil {
				return total, e
			}
			n, e := res.RowsAffected()
			if e != nil {
				return total, e
			}
			if n < 64 {
				break
			}
		}

	}
	return total, nil
}
