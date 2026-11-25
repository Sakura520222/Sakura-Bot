// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package lifecycle

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"regexp"
	"sort"
	"strings"
)

type catalogue map[string]map[string]bool

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func ident(s string) string { return "`" + s + "`" } // only validated database metadata or static names
func (s *Service) catalog(ctx context.Context) (catalogue, error) {
	c := catalogue{}
	if s.dialect == database.DialectMySQL {
		rows, err := s.db.QueryContext(ctx, `SELECT c.TABLE_NAME,c.COLUMN_NAME FROM information_schema.COLUMNS c JOIN information_schema.TABLES t
       ON t.TABLE_SCHEMA=c.TABLE_SCHEMA AND t.TABLE_NAME=c.TABLE_NAME WHERE c.TABLE_SCHEMA=DATABASE() AND t.TABLE_TYPE='BASE TABLE'`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var table, col string
			if err := rows.Scan(&table, &col); err != nil {
				return nil, err
			}
			if c[table] == nil {
				c[table] = map[string]bool{}
			}
			c[table][col] = true
		}
		return c, rows.Err()
	}
	rows, err := s.db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table'")
	if err != nil {
		return nil, err
	}
	var tables []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			break
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err != nil {
		return nil, err
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, table := range tables {
		if !identifier.MatchString(table) {
			return nil, errOwnership
		}
		cols, err := s.db.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
		if err != nil {
			return nil, err
		}
		c[table] = map[string]bool{}
		for cols.Next() {
			var n string
			if err = cols.Scan(&n); err != nil {
				break
			}
			c[table][n] = true
		}
		cols.Close()
		if err != nil {
			return nil, err
		}
		if err = cols.Err(); err != nil {
			return nil, err
		}
	}
	return c, nil
}

type relation struct {
	child, parent string
	cols, refs    []string
}

// Only schema-inventoried, tenant-keyed application tables may be purged.
// Discover FK ordering so new tenant modules are included without hand-maintained DELETE lists.
func (s *Service) relations(ctx context.Context, c catalogue) ([]relation, error) {
	groups := map[string]*relation{}
	add := func(ch, p, k, col, ref string) error {
		if !c[ch]["tenant_id"] || !c[p]["tenant_id"] || ch == p {
			return nil
		}
		for _, v := range []string{ch, p, col, ref} {
			if !identifier.MatchString(v) {
				return errOwnership
			}
		}
		key := ch + "." + k
		if groups[key] == nil {
			groups[key] = &relation{child: ch, parent: p}
		}
		v := groups[key]
		v.cols = append(v.cols, col)
		v.refs = append(v.refs, ref)
		return nil
	}
	if s.dialect == database.DialectMySQL {
		rows, err := s.db.QueryContext(ctx, `SELECT TABLE_NAME,REFERENCED_TABLE_NAME,CONSTRAINT_NAME,COLUMN_NAME,REFERENCED_COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA=DATABASE() AND REFERENCED_TABLE_SCHEMA=DATABASE() AND REFERENCED_TABLE_NAME IS NOT NULL ORDER BY TABLE_NAME,CONSTRAINT_NAME,ORDINAL_POSITION`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var ch, p, k, col, ref string
			if err := rows.Scan(&ch, &p, &k, &col, &ref); err != nil {
				return nil, err
			}
			if err := add(ch, p, k, col, ref); err != nil {
				return nil, err
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		for ch, cols := range c {
			if !cols["tenant_id"] {
				continue
			}
			rows, err := s.db.QueryContext(ctx, `SELECT id,"table","from","to" FROM pragma_foreign_key_list(?) ORDER BY id,seq`, ch)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id int
				var p, col, ref string
				if err = rows.Scan(&id, &p, &col, &ref); err != nil {
					break
				}
				err = add(ch, p, fmt.Sprint(id), col, ref)
				if err != nil {
					break
				}
			}
			rows.Close()
			if err != nil {
				return nil, err
			}
			if err = rows.Err(); err != nil {
				return nil, err
			}
		}
	}
	var out []relation
	for _, r := range groups {
		out = append(out, *r)
	}
	return out, nil
}
func deletionOrder(c catalogue, rels []relation) ([]string, error) {
	pending := map[string]bool{}
	for name, cols := range c {
		if cols["tenant_id"] && name != "tenant_erasure_jobs" && name != "tenant_exports" && name != "tenant_storage_locations" {
			if !identifier.MatchString(name) {
				return nil, errOwnership
			}
			pending[name] = true
		}
	}
	var out []string
	for len(pending) > 0 {
		parents := map[string]bool{}
		for _, r := range rels {
			if pending[r.child] && pending[r.parent] {
				parents[r.parent] = true
			}
		}
		var leaf []string
		for n := range pending {
			if !parents[n] {
				leaf = append(leaf, n)
			}
		}
		if len(leaf) == 0 {
			return nil, errOwnership
		}
		sort.Strings(leaf)
		out = append(out, leaf...)
		for _, n := range leaf {
			delete(pending, n)
		}
	}
	return out, nil
}
func checkBoundaries(ctx context.Context, tx *sql.Tx, rels []relation, tid string) error {
	for _, r := range rels {
		// Composite keys carrying tenant_id already prevent cross-tenant cascades.
		matched := false
		var on []string
		for i, col := range r.cols {
			if col == "tenant_id" && r.refs[i] == "tenant_id" {
				matched = true
			}
			on = append(on, "c."+ident(col)+"=p."+ident(r.refs[i]))
		}
		if matched {
			continue
		}
		var found int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM "+ident(r.child)+" c JOIN "+ident(r.parent)+" p ON "+strings.Join(on, " AND ")+" WHERE p.tenant_id=? AND (c.tenant_id<>? OR c.tenant_id IS NULL) LIMIT 1", tid, tid).Scan(&found)
		if err == nil {
			return errOwnership
		}
		if err != sql.ErrNoRows {
			return err
		}
	}
	return nil
}
