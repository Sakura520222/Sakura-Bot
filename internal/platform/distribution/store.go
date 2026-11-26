// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"time"
)

var ErrRule = errors.New("invalid distribution rule")
var ErrCycle = errors.New("distribution route would form a cycle")
var ErrConflict = errors.New("distribution state changed")
var ErrMissing = errors.New("distribution resource unavailable")

type Store struct {
	db      *database.PlatformDB
	scoped  *database.ScopedDB
	dialect database.Dialect
	admit   func(context.Context, *database.TenantTx) error
	now     func() time.Time
}

func New(db *database.PlatformDB, d database.Dialect, admit func(context.Context, *database.TenantTx) error) *Store {
	return &Store{db: db, scoped: db.Scoped(), dialect: d, admit: admit, now: time.Now}
}
func (s *Store) lockSuffix() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}

type Rule struct {
	ID                   string                `json:"id"`
	Tenant               string                `json:"-"`
	Community            string                `json:"community_id"`
	Source               string                `json:"source_asset"`
	Target               string                `json:"target_asset"`
	Mode                 string                `json:"mode"`
	Edits                bool                  `json:"sync_edits"`
	Delete               string                `json:"delete_policy"`
	Enabled              bool                  `json:"enabled"`
	Since                int64                 `json:"enabled_since"`
	Revision             int64                 `json:"revision"`
	SourceChat           int64                 `json:"source_chat_id"`
	TargetChat           int64                 `json:"target_chat_id"`
	Locale               string                `json:"-"`
	Smart                *SmartPolicy          `json:"smart,omitempty"`
	Reconciliation       *ReconciliationStatus `json:"reconciliation,omitempty"`
	TargetReconciliation *ReconciliationStatus `json:"target_reconciliation,omitempty"`
	Consent              bool                  `json:"-"`
}

const ruleSelect = `SELECT r.id,r.tenant_id,r.community_id,r.source_asset,r.target_asset,r.mode,r.sync_edits,r.delete_policy,r.enabled,r.enabled_since,r.revision,
 s.telegram_chat_id,t.telegram_chat_id,(SELECT co.locale FROM communities co WHERE co.tenant_id=r.tenant_id AND co.id=r.community_id),
 COALESCE((SELECT p.policy_json FROM forward_smart_policies p WHERE p.tenant_id=r.tenant_id AND p.rule_id=r.id),'') FROM forwarding_rules r
 JOIN managed_chats s ON s.id=r.source_asset AND s.tenant_id=r.tenant_id AND s.community_id=r.community_id AND s.enabled=TRUE AND s.chat_type='channel'
 JOIN managed_chats t ON t.id=r.target_asset AND t.tenant_id=r.tenant_id AND t.community_id=r.community_id AND t.enabled=TRUE AND t.chat_type='channel'
 AND EXISTS (SELECT 1 FROM tenants tn WHERE tn.id=r.tenant_id AND tn.status='active') `

type scanner interface{ Scan(...any) error }

func scanRule(row scanner) (Rule, error) {
	var r Rule
	var policy string
	err := row.Scan(&r.ID, &r.Tenant, &r.Community, &r.Source, &r.Target, &r.Mode, &r.Edits, &r.Delete, &r.Enabled, &r.Since, &r.Revision, &r.SourceChat, &r.TargetChat, &r.Locale, &policy)
	if err == nil && policy != "" {
		err = json.Unmarshal([]byte(policy), &r.Smart)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrMissing
	}
	return r, err
}
func (s *Store) locked(ctx context.Context, tx *database.TenantTx, c, id string) (Rule, error) {
	tid, _ := tenant.RequireTenantID(ctx)
	row, err := tx.QueryRowContext(ctx, ruleSelect+" WHERE r.tenant_id=? AND r.community_id=? AND r.id=?"+s.lockSuffix(), tid, c, id)
	if err != nil {
		return Rule{}, err
	}
	return scanRule(row)
}
func (s *Store) List(ctx context.Context, c string) ([]Rule, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.scoped.QueryContext(ctx, ruleSelect+" WHERE r.tenant_id=? AND r.community_id=? ORDER BY r.id", tid, c)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Rule{}
	for rows.Next() {
		r, err := scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		if err := s.loadReconciliation(ctx, tid, c, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}
func valid(r Rule) bool {
	return (r.Mode == "smart" || (r.Mode == "copy" || r.Mode == "native") && r.Smart == nil) && (r.Delete == "mark" || r.Delete == "delete" || r.Delete == "keep") && r.Source != "" && r.Target != "" && r.Source != r.Target
}
func (s *Store) Save(ctx context.Context, c string, r Rule) (Rule, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return Rule{}, err
	}
	if !valid(r) || r.Revision < 0 || c == "" {
		return Rule{}, ErrRule
	}
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if r.ID == "" {
			if r.Revision != 0 || s.admit == nil {
				return ErrRule
			}
			// Admission locks the tenant, serializing quota and graph mutations.
			if err := s.admit(ctx, tx); err != nil {
				return err
			}
			row, err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM managed_chats WHERE tenant_id=? AND community_id=? AND id IN (?,?) AND enabled=TRUE AND chat_type='channel'`, tc.TenantID, c, r.Source, r.Target)
			if err != nil {
				return err
			}
			var available int
			if err = row.Scan(&available); err != nil {
				return err
			}
			if available != 2 {
				return ErrMissing
			}
			if err = checkRoute(ctx, tx, tc.TenantID, c, r.Source, r.Target); err != nil {
				return err
			}
			r.ID = database.NewUUIDv7Hex()
			_, err = tx.ExecContext(ctx, `INSERT INTO forwarding_rules(id,tenant_id,community_id,source_asset,target_asset,mode,sync_edits,delete_policy,enabled,enabled_since,revision,created_by,updated_by)
        VALUES(?,?,?,?,?,?,?,?,?,?,1,?,?)`, r.ID, tc.TenantID, c, r.Source, r.Target, r.Mode, r.Edits, r.Delete, r.Enabled, s.now().Unix(), tc.ActorID, tc.ActorID)
			if err != nil {
				return err
			}
		} else {
			current, err := s.locked(ctx, tx, c, r.ID)
			if err != nil {
				return err
			}
			if r.Revision != current.Revision {
				return ErrConflict
			}
			if r.Source != current.Source || r.Target != current.Target || r.Mode != current.Mode {
				return ErrRule
			}
			since := current.Since
			if r.Enabled && !current.Enabled {
				since = s.now().Unix()
			}
			_, err = tx.ExecContext(ctx, `UPDATE forwarding_rules SET enabled=?,enabled_since=?,sync_edits=?,delete_policy=?,revision=revision+1,updated_by=?
          WHERE tenant_id=? AND community_id=? AND id=?`, r.Enabled, since, r.Edits, r.Delete, tc.ActorID, tc.TenantID, c, r.ID)
			if err != nil {
				return err
			}
			if !r.Enabled {
				if _, err = tx.ExecContext(ctx, `DELETE FROM forward_reconciliation WHERE tenant_id=? AND community_id=? AND rule_id=?`, tc.TenantID, c, r.ID); err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='paused',reason_code='rule_paused',lease_id='',desired_json='' WHERE tenant_id=? AND rule_id=? AND sync_status IN ('pending','working','failed')`, tc.TenantID, r.ID)
				if err != nil {
					return err
				}
			}
		}
		if r.Mode == "smart" && r.Enabled {
			if !r.Consent || r.Smart == nil || !r.Smart.valid() {
				return ErrSmartConsent
			}
			policy := *r.Smart
			policy.Owner = tc.ActorID
			r.Smart = &policy
			r.Tenant = tc.TenantID
			if err = s.smartAuthorized(ctx, tx, r); err != nil {
				return err
			}
			buf, err := json.Marshal(r.Smart)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM forward_smart_policies WHERE tenant_id=? AND rule_id=?`, tc.TenantID, r.ID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO forward_smart_policies(tenant_id,rule_id,policy_json) VALUES(?,?,?)`, tc.TenantID, r.ID, string(buf)); err != nil {
				return err
			}
		}
		r, err = s.locked(ctx, tx, c, r.ID)
		return err
	})
	return r, err
}
func checkRoute(ctx context.Context, tx *database.TenantTx, tid, c, src, dst string) error {
	rows, err := tx.QueryContext(ctx, `SELECT source_asset,target_asset FROM forwarding_rules WHERE tenant_id=? AND community_id=?`, tid, c)
	if err != nil {
		return err
	}
	defer rows.Close()
	edges := map[string][]string{}
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		if a == src && b == dst {
			return ErrConflict
		}
		edges[a] = append(edges[a], b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	queue := []string{dst}
	seen := map[string]bool{}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		if at == src {
			return ErrCycle
		}
		if !seen[at] {
			seen[at] = true
			queue = append(queue, edges[at]...)
		}
	}
	return nil
}
func (s *Store) Remove(ctx context.Context, c, id string, rev int64) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		r, err := s.locked(ctx, tx, c, id)
		if err != nil {
			return err
		}
		if r.Revision != rev {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM forwarding_rules WHERE tenant_id=? AND community_id=? AND id=?`, tid, c, id)
		return err
	})
}
