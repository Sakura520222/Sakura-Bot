// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	ReconciliationCurrent     = "current"
	ReconciliationPaging      = "catching_up"
	ReconciliationGap         = "history_gap"
	ReconciliationUnavailable = "retrying"
	ReconciliationProtected   = "protected"
)

type ReconciliationStatus struct {
	State     string `json:"state"`
	CheckedAt int64  `json:"checked_at"`
}

type ReconciliationWork struct {
	Rule  Rule
	BotID int64
	PTS   int64
	lease string
}

type ReconciliationChange struct {
	Content Content
	Deleted bool
}

type ReconciliationResult struct {
	State    string
	PTS      int64
	Delay    time.Duration
	Earliest time.Duration
	Changes  []ReconciliationChange
}

// The platform scan routes IDs only. The tenant transaction rechecks the live
// bindings and takes the same rule lock used by saves and distribution claims.
func (s *Store) ClaimReconciliation(ctx context.Context, botID int64) (*ReconciliationWork, error) {
	now := s.now().UnixMilli()
	var tid, community, id string
	err := s.db.Raw().QueryRowContext(ctx, `SELECT r.tenant_id,r.community_id,r.id FROM forwarding_rules r
 JOIN tenants tn ON tn.id=r.tenant_id AND tn.status='active'
 JOIN managed_chats src ON src.id=r.source_asset AND src.tenant_id=r.tenant_id AND src.community_id=r.community_id AND src.enabled=TRUE AND src.chat_type='channel'
 JOIN managed_chats dst ON dst.id=r.target_asset AND dst.tenant_id=r.tenant_id AND dst.community_id=r.community_id AND dst.enabled=TRUE AND dst.chat_type='channel'
 LEFT JOIN forward_reconciliation f ON f.rule_id=r.id AND f.tenant_id=r.tenant_id AND f.community_id=r.community_id
 WHERE r.enabled=TRUE AND (f.rule_id IS NULL OR f.bot_id<>? OR (f.due_at<=? AND f.lease_until<=?))
 ORDER BY COALESCE(f.due_at,r.enabled_since*1000),r.id LIMIT 1`, botID, now, now).Scan(&tid, &community, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid, CommunityID: community})
	var work *ReconciliationWork
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		rule, err := s.locked(ctx, tx, community, id)
		if errors.Is(err, ErrMissing) || err == nil && !rule.Enabled {
			return nil
		}
		if err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, `SELECT bot_id,pts,due_at,lease_until FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=? AND rule_id=?`+s.lockSuffix(), tid, community, id)
		if err != nil {
			return err
		}
		var owner, pts, due, until int64
		switch err = row.Scan(&owner, &pts, &due, &until); {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO forward_reconciliation(rule_id,tenant_id,community_id,bot_id)
 VALUES(?,?,?,?)`, id, tid, community, botID)
		case err == nil && owner != botID:
			_, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET bot_id=?,pts=0,status='',checked_at=0,due_at=0,earliest_at=0,lease_id='',lease_until=0
 WHERE tenant_id=? AND community_id=? AND rule_id=?`, botID, tid, community, id)
			pts = 0
		case err == nil && (due > now || until > now):
			return nil
		}
		if err != nil {
			return err
		}
		lease := database.NewUUIDv7Hex()
		_, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET lease_id=?,lease_until=?
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=?`, lease, now+time.Minute.Milliseconds(), tid, community, id, botID)
		if err == nil {
			work = &ReconciliationWork{Rule: rule, BotID: botID, PTS: pts, lease: lease}
		}
		return err
	})
	return work, err
}

// FinishReconciliation commits the replayed messages and the upstream cursor
// together. A late result from a replaced lease or edited rule cannot advance it.
func (s *Store) FinishReconciliation(ctx context.Context, work ReconciliationWork, result ReconciliationResult) error {
	rule := work.Rule
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: rule.Tenant, CommunityID: rule.Community})
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		current, err := s.locked(ctx, tx, rule.Community, rule.ID)
		if errors.Is(err, ErrMissing) || err == nil && !current.Enabled {
			return nil
		}
		if err != nil {
			return err
		}
		now := s.now().UnixMilli()
		row, err := tx.QueryRowContext(ctx, `SELECT pts,status FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=? AND lease_id=? AND lease_until>?`+s.lockSuffix(),
			rule.Tenant, rule.Community, rule.ID, work.BotID, work.lease, now)
		if err != nil {
			return err
		}
		var pts int64
		var state string
		if err = row.Scan(&pts, &state); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if current.Revision != rule.Revision || current.SourceChat != rule.SourceChat || current.TargetChat != rule.TargetChat {
			_, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET lease_id='',lease_until=0
 WHERE tenant_id=? AND community_id=? AND rule_id=?`, rule.Tenant, rule.Community, rule.ID)
			return err
		}
		nextState, nextPTS := result.State, pts
		switch nextState {
		case ReconciliationCurrent, ReconciliationPaging:
			if result.PTS < pts || result.PTS <= 0 || result.PTS == pts && (nextState == ReconciliationPaging || len(result.Changes) > 0) {
				return ErrConflict
			}
			for _, change := range result.Changes {
				if change.Content.ID <= 0 || !change.Deleted && change.Content.SourcePTS < result.PTS {
					return ErrConflict
				}
				if err := s.observeSource(ctx, tx, current, work.BotID, 0, change.Content, change.Deleted); err != nil {
					return err
				}
			}
			nextPTS = result.PTS
		case ReconciliationUnavailable, ReconciliationProtected:
			if state == ReconciliationPaging {
				nextState = ReconciliationPaging
			}
		case ReconciliationGap:
			// Keep the last proven position. Telegram no longer has the entire gap.
		default:
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET pts=?,status=?,checked_at=?,due_at=?,earliest_at=?,lease_id='',lease_until=0
 WHERE tenant_id=? AND community_id=? AND rule_id=?`,
			nextPTS, nextState, now, now+result.Delay.Milliseconds(), now+result.Earliest.Milliseconds(), rule.Tenant, rule.Community, rule.ID)
		return err
	})
}

// ScheduleReconciliation moves an existing check ahead without overriding the
// sender's RPC wait or starting a second check for the rule.
func (s *Store) ScheduleReconciliation(ctx context.Context, community, id string) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		rule, err := s.locked(ctx, tx, community, id)
		if err != nil {
			return err
		}
		if !rule.Enabled {
			return ErrConflict
		}
		row, err := tx.QueryRowContext(ctx, `SELECT due_at,checked_at,earliest_at,lease_until FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=? AND rule_id=?`+s.lockSuffix(), tid, community, id)
		if err != nil {
			return err
		}
		var due, checked, earliest, leaseUntil int64
		if err = row.Scan(&due, &checked, &earliest, &leaseUntil); errors.Is(err, sql.ErrNoRows) {
			return ErrMissing
		} else if err != nil {
			return err
		}
		next := max(s.now().UnixMilli(), earliest, checked+time.Minute.Milliseconds())
		if due <= next || leaseUntil > s.now().UnixMilli() {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET due_at=?
 WHERE tenant_id=? AND community_id=? AND rule_id=?`, next, tid, community, id)
		return err
	})
}

func (s *Store) loadReconciliation(ctx context.Context, tid, community string, rules []Rule) error {
	rows, err := s.scoped.QueryContext(ctx, `SELECT rule_id,status,checked_at FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=?`, tid, community)
	if err != nil {
		return err
	}
	defer rows.Close()
	statuses := make(map[string]ReconciliationStatus, len(rules))
	for rows.Next() {
		var id string
		var status ReconciliationStatus
		if err := rows.Scan(&id, &status.State, &status.CheckedAt); err != nil {
			return err
		}
		statuses[id] = status
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range rules {
		if status, ok := statuses[rules[i].ID]; ok && rules[i].Enabled && status.State != "" {
			rules[i].Reconciliation = &status
		}
	}
	return nil
}

func (s *Store) reconciliationPaging(ctx context.Context, tx *database.TenantTx, rule Rule, botID int64) (bool, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=? AND status=?)`,
		rule.Tenant, rule.Community, rule.ID, botID, ReconciliationPaging)
	if err != nil {
		return false, err
	}
	var paging bool
	err = row.Scan(&paging)
	return paging, err
}
