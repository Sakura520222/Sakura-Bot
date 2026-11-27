// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	ReconciliationCurrent     = "current"
	ReconciliationPaging      = "catching_up"
	ReconciliationBackfill    = "backfilling"
	ReconciliationGap         = "history_gap"
	ReconciliationUnavailable = "retrying"
	ReconciliationProtected   = "protected"
)

type ReconciliationSide string

const (
	ReconcileEither ReconciliationSide = ""
	ReconcileSource ReconciliationSide = "source"
	ReconcileTarget ReconciliationSide = "target"
)

type ReconciliationStatus struct {
	State     string `json:"state"`
	CheckedAt int64  `json:"checked_at"`
}

type ReconciliationWork struct {
	Rule         Rule
	BotID        int64
	PTS          int64
	Side         ReconciliationSide
	Backfill     BackfillCursor
	lease        string
	claimedAt    int64
	wakeRevision int64
}

type ReconciliationChange struct {
	Content    Content
	Deleted    bool
	Unreadable bool
}

type ReconciliationResult struct {
	State        string
	PTS          int64
	Delay        time.Duration
	Earliest     time.Duration
	Changes      []ReconciliationChange
	Anchor       *mtproto.ChannelHistoryAnchor
	StartAfterID int64
	Backfill     *BackfillPage
}

// The platform scan routes IDs only. The tenant transaction rechecks the live
// bindings and takes the same rule lock used by saves and distribution claims.
func (s *Store) ClaimReconciliation(ctx context.Context, botID int64, selected ReconciliationSide) (*ReconciliationWork, error) {
	return s.claimReconciliation(ctx, botID, selected, "", "", "")
}

func (s *Store) ClaimUserBotReconciliation(ctx context.Context, botID int64, account string) (*ReconciliationWork, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	if account == "" || botID <= 0 {
		return nil, ErrRule
	}
	return s.claimReconciliation(ctx, botID, ReconcileSource, tid, account, "")
}

func (s *Store) ClaimEdgeReconciliation(ctx context.Context, botID int64, device string) (*ReconciliationWork, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	if device == "" || botID <= 0 {
		return nil, ErrRule
	}
	return s.claimReconciliation(ctx, botID, ReconcileSource, tid, "", device)
}

func (s *Store) claimReconciliation(ctx context.Context, botID int64, selected ReconciliationSide, tenantID, account, edge string) (*ReconciliationWork, error) {
	now := s.now().UnixMilli()
	var tid, community, id string
	var side ReconciliationSide
	err := s.db.Raw().QueryRowContext(ctx, `SELECT r.tenant_id,r.community_id,r.id,side_list.side FROM forwarding_rules r
 JOIN tenants tn ON tn.id=r.tenant_id AND tn.status='active'`+sourceJoins+`
 JOIN managed_chats dst ON dst.id=r.target_asset AND dst.tenant_id=r.tenant_id AND dst.community_id=r.community_id AND dst.enabled=TRUE AND dst.chat_type='channel'
 CROSS JOIN (SELECT 'source' AS side UNION ALL SELECT 'target') side_list
 LEFT JOIN forward_reconciliation f ON f.rule_id=r.id AND f.tenant_id=r.tenant_id AND f.community_id=r.community_id AND f.side=side_list.side
 WHERE r.enabled=TRUE AND `+usableSource+` AND (?='' OR side_list.side=?) AND (?='' OR r.tenant_id=?)
 AND ((?='' AND ?='' AND (side_list.side='target' OR r.source_asset IS NOT NULL)) OR r.source_userbot=? OR r.source_edge=?)
 AND (f.rule_id IS NULL OR f.bot_id<>? OR (f.due_at<=? AND f.lease_until<=?))
 AND (side_list.side='source' OR f.backfill_pts>0 OR f.status='catching_up' OR EXISTS (
   SELECT 1 FROM forward_message_mappings m WHERE m.tenant_id=r.tenant_id AND m.community_id=r.community_id AND m.rule_id=r.id
     AND m.bot_id=? AND m.target_chat_id=dst.telegram_chat_id AND m.target_message_id>0 AND m.applied_hash<>''
     AND m.sync_status IN ('sent','pending','working','failed','blocked')))
 ORDER BY COALESCE(f.due_at,r.enabled_since*1000),r.id,side_list.side LIMIT 1`,
		selected, selected, tenantID, tenantID, account, edge, account, edge, botID, now, now, botID).Scan(&tid, &community, &id, &side)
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
		if side == ReconcileSource {
			if rule.External == nil && (account != "" || edge != "") ||
				rule.External != nil && (rule.External.UserBot != account || rule.External.Edge != edge) {
				return nil
			}
		}
		row, err := tx.QueryRowContext(ctx, `SELECT bot_id,pts,due_at,lease_until,wake_revision,
 backfill_pts,backfill_top_id,backfill_before_id,backfill_through_id,backfill_mappings FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND side=?`+s.lockSuffix(), tid, community, id, side)
		if err != nil {
			return err
		}
		var owner, pts, due, until, wakeRevision int64
		var history BackfillCursor
		switch err = row.Scan(&owner, &pts, &due, &until, &wakeRevision, &history.PTS, &history.TopID, &history.BeforeID, &history.ThroughID, &history.Mappings); {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO forward_reconciliation(rule_id,tenant_id,community_id,bot_id,side)
 VALUES(?,?,?,?,?)`, id, tid, community, botID, side)
		case err == nil && owner != botID:
			_, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET bot_id=?,pts=0,status='',checked_at=0,due_at=0,earliest_at=0,lease_id='',lease_until=0,wake_revision=0
 ,backfill_pts=0,backfill_top_id=0,backfill_before_id=0,backfill_through_id=0,backfill_mappings=FALSE
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND side=?`, botID, tid, community, id, side)
			pts, wakeRevision = 0, 0
			history = BackfillCursor{}
		case err == nil && (due > now || until > now):
			return nil
		}
		if err != nil {
			return err
		}
		lease := database.NewUUIDv7Hex()
		_, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET lease_id=?,lease_until=?
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=? AND side=?`, lease, now+time.Minute.Milliseconds(), tid, community, id, botID, side)
		if err == nil {
			work = &ReconciliationWork{Rule: rule, BotID: botID, PTS: pts, Side: side, Backfill: history, lease: lease, claimedAt: now, wakeRevision: wakeRevision}
		}
		return err
	})
	return work, err
}

// FinishReconciliation commits the replayed messages and the upstream cursor
// together. A late result from a replaced lease or edited rule cannot advance it.
func (s *Store) FinishReconciliation(ctx context.Context, work ReconciliationWork, result ReconciliationResult) error {
	if work.Side == ReconcileSource && work.Rule.External != nil {
		return ErrConflict
	}
	return s.finishReconciliation(ctx, work, result, nil)
}

// FinishCollected commits only while the worker still holds its collection
// lease. The account guard runs inside the same transaction as the rule.
func (s *Store) FinishCollected(ctx context.Context, work ReconciliationWork, result ReconciliationResult, guard func(context.Context, *database.TenantTx) error) error {
	if guard == nil || work.Side != ReconcileSource || work.Rule.External == nil {
		return ErrConflict
	}
	return s.finishReconciliation(ctx, work, result, guard)
}

func (s *Store) finishReconciliation(ctx context.Context, work ReconciliationWork, result ReconciliationResult, guard func(context.Context, *database.TenantTx) error) error {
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
		row, err := tx.QueryRowContext(ctx, `SELECT pts,status,wake_revision,
 backfill_pts,backfill_top_id,backfill_before_id,backfill_through_id,backfill_mappings FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=? AND side=? AND lease_id=? AND lease_until>?`+s.lockSuffix(),
			rule.Tenant, rule.Community, rule.ID, work.BotID, work.Side, work.lease, now)
		if err != nil {
			return err
		}
		var pts, wakeRevision int64
		var state string
		var history BackfillCursor
		if err = row.Scan(&pts, &state, &wakeRevision, &history.PTS, &history.TopID, &history.BeforeID, &history.ThroughID, &history.Mappings); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if current.Revision != rule.Revision || current.SourceChat != rule.SourceChat || current.TargetChat != rule.TargetChat || !sameExternalSource(rule.External, current.External) {
			_, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET lease_id='',lease_until=0
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND side=?`, rule.Tenant, rule.Community, rule.ID, work.Side)
			return err
		}
		nextState, nextPTS := result.State, pts
		if history != work.Backfill || pts != work.PTS {
			return ErrConflict
		}
		if guard != nil {
			if err = guard(ctx, tx); err != nil {
				return err
			}
		}
		switch nextState {
		case ReconciliationBackfill:
			nextState, nextPTS, history, err = s.finishBackfill(ctx, tx, work, result)
			if err != nil {
				return err
			}
		case ReconciliationCurrent, ReconciliationPaging:
			if history.PTS != 0 || result.PTS < pts || result.PTS <= 0 || result.PTS == pts && (nextState == ReconciliationPaging || len(result.Changes) > 0) {
				return ErrConflict
			}
			retryTargetPage := false
			for _, change := range result.Changes {
				if change.Content.ID <= 0 || change.Unreadable || !change.Deleted && change.Content.SourcePTS < result.PTS {
					return ErrConflict
				}
				if work.Side == ReconcileTarget {
					stale, err := s.observeTarget(ctx, tx, current.Tenant, current.Community, current.ID, current.TargetChat, work.BotID, change, work.claimedAt)
					if err != nil {
						return err
					}
					retryTargetPage = retryTargetPage || stale
				} else if err := s.observeSource(ctx, tx, current, work.BotID, 0, change.Content, change.Deleted); err != nil {
					return err
				}
			}
			if retryTargetPage {
				// A delivery finished after the page was claimed. Read again
				// before comparing it with a potentially older target snapshot.
				nextState = ReconciliationUnavailable
				result.Delay = max(time.Second, result.Earliest)
			} else {
				nextPTS = result.PTS
			}
		case ReconciliationUnavailable, ReconciliationProtected:
			if state == ReconciliationPaging {
				nextState = ReconciliationPaging
			} else if history.PTS > 0 && result.State == ReconciliationUnavailable {
				nextState = ReconciliationBackfill
			}
		case ReconciliationGap:
			// Keep the last proven position. Telegram no longer has the entire gap.
		default:
			return ErrConflict
		}
		due, earliest := now+result.Delay.Milliseconds(), now+result.Earliest.Milliseconds()
		// A wake arriving during a Telegram request needs one more pass after
		// the current result commits. Failed reads retain their backoff.
		if wakeRevision > work.wakeRevision &&
			(result.State == ReconciliationCurrent || result.State == ReconciliationPaging || result.State == ReconciliationBackfill) {
			due = min(due, earliest)
		}
		_, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET pts=?,status=?,checked_at=?,due_at=?,earliest_at=?,lease_id='',lease_until=0
 ,backfill_pts=?,backfill_top_id=?,backfill_before_id=?,backfill_through_id=?,backfill_mappings=?
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND side=?`,
			nextPTS, nextState, now, due, earliest,
			history.PTS, history.TopID, history.BeforeID, history.ThroughID, history.Mappings,
			rule.Tenant, rule.Community, rule.ID, work.Side)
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
		rows, err := tx.QueryContext(ctx, `SELECT side,due_at,checked_at,earliest_at,lease_until FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=? AND rule_id=?`+s.lockSuffix(), tid, community, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		dueBySide := make(map[ReconciliationSide]int64, 2)
		now := s.now().UnixMilli()
		found := false
		for rows.Next() {
			var side ReconciliationSide
			var due, checked, earliest, leaseUntil int64
			if err = rows.Scan(&side, &due, &checked, &earliest, &leaseUntil); err != nil {
				return err
			}
			found = true
			next := max(now, earliest, checked+time.Minute.Milliseconds())
			if due > next && leaseUntil <= now {
				dueBySide[side] = next
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if !found {
			return ErrMissing
		}
		for side, next := range dueBySide {
			if _, err = tx.ExecContext(ctx, `UPDATE forward_reconciliation SET due_at=?
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND side=?`, next, tid, community, id, side); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) loadReconciliation(ctx context.Context, tid, community string, rules []Rule) error {
	rows, err := s.scoped.QueryContext(ctx, `SELECT rule_id,side,status,checked_at FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=?`, tid, community)
	if err != nil {
		return err
	}
	defer rows.Close()
	source := make(map[string]ReconciliationStatus, len(rules))
	target := make(map[string]ReconciliationStatus, len(rules))
	for rows.Next() {
		var id string
		var side ReconciliationSide
		var status ReconciliationStatus
		if err := rows.Scan(&id, &side, &status.State, &status.CheckedAt); err != nil {
			return err
		}
		if side == ReconcileSource {
			source[id] = status
		} else if side == ReconcileTarget {
			target[id] = status
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range rules {
		rule := &rules[i]
		if !rule.Enabled {
			continue
		}
		if status := source[rule.ID]; status.State != "" {
			rule.Reconciliation = &status
		}
		if status := target[rule.ID]; status.State != "" {
			rule.TargetReconciliation = &status
		}
	}
	return nil
}

func (s *Store) reconciliationPaging(ctx context.Context, tx *database.TenantTx, rule Rule, botID int64) (bool, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=? AND side='source' AND (status=? OR backfill_pts>0))`,
		rule.Tenant, rule.Community, rule.ID, botID, ReconciliationPaging)
	if err != nil {
		return false, err
	}
	var paging bool
	err = row.Scan(&paging)
	return paging, err
}
