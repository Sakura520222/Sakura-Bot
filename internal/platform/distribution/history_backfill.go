// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const historyIDEnd = int64(math.MaxInt32) + 1
const SourceHistoryUnavailable = "source_history_unavailable"

type BackfillCursor struct {
	PTS       int64
	TopID     int64
	BeforeID  int64
	ThroughID int64
	Mappings  bool
}

type BackfillPage struct {
	IDs         []int64
	SnapshotPTS int64
}

// BackfillIDs lists the next bounded page. Only a source scan ever reads
// unmapped IDs, and never beyond the exact channel's gap anchor.
func (s *Store) BackfillIDs(ctx context.Context, work ReconciliationWork) ([]int64, error) {
	b := work.Backfill
	if b.PTS <= 0 || b.BeforeID < 1 || b.BeforeID > historyIDEnd {
		return nil, ErrConflict
	}
	ids := make([]int64, 0, mtproto.ChannelSnapshotLimit)
	if !b.Mappings {
		for id := b.BeforeID - 1; id > b.ThroughID && len(ids) < mtproto.ChannelSnapshotLimit; id-- {
			ids = append(ids, id)
		}
		return ids, nil
	}
	r := work.Rule
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: r.Tenant, CommunityID: r.Community})
	query := `SELECT source_message_id FROM forward_message_mappings
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=? AND source_chat_id=?
   AND source_message_id>0 AND source_message_id<? AND source_deleted=FALSE
 ORDER BY source_message_id DESC LIMIT ?`
	chat := r.SourceChat
	if work.Side == ReconcileTarget {
		chat = r.TargetChat
		query = `SELECT DISTINCT target_message_id FROM forward_message_mappings
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=? AND target_chat_id=?
   AND target_message_id>0 AND target_message_id<? AND applied_hash<>''
   AND sync_status IN ('sent','pending','working','failed','blocked','awaiting_review','rejected')
 ORDER BY target_message_id DESC LIMIT ?`
	}
	rows, err := s.scoped.QueryContext(ctx, query, r.Tenant, r.Community, r.ID, work.BotID, chat, b.BeforeID, mtproto.ChannelSnapshotLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) finishBackfill(ctx context.Context, tx *database.TenantTx, work ReconciliationWork, result ReconciliationResult) (string, int64, BackfillCursor, error) {
	b := work.Backfill
	if a := result.Anchor; a != nil {
		if b.PTS != 0 || result.Backfill != nil || len(result.Changes) != 0 ||
			a.PTS <= work.PTS || a.PTS >= historyIDEnd || a.TopMessageID < 0 || a.TopMessageID >= historyIDEnd {
			return "", 0, b, ErrConflict
		}
		if result.StartAfterID != 0 {
			if work.PTS != 0 || work.Side != ReconcileSource || work.Rule.External == nil ||
				result.StartAfterID < 0 || result.StartAfterID > a.TopMessageID {
				return "", 0, b, ErrConflict
			}
			b.ThroughID = result.StartAfterID
		}
		b.PTS, b.TopID, b.BeforeID = a.PTS, a.TopMessageID, a.TopMessageID+1
		if work.Side == ReconcileTarget || b.TopID <= b.ThroughID {
			b.Mappings, b.BeforeID = true, historyIDEnd
		}
		return ReconciliationBackfill, work.PTS, b, nil
	}
	page := result.Backfill
	if page == nil || b.PTS <= work.PTS || len(page.IDs) > mtproto.ChannelSnapshotLimit {
		return "", 0, b, ErrConflict
	}
	if len(page.IDs) == 0 {
		if !b.Mappings || len(result.Changes) != 0 {
			return "", 0, b, ErrConflict
		}
		through := b.ThroughID
		if work.Side == ReconcileSource {
			through = max(through, b.TopID)
		}
		// Rejoin ordinary difference pagination at the exact saved anchor.
		return ReconciliationPaging, b.PTS, BackfillCursor{ThroughID: through}, nil
	}
	if page.SnapshotPTS < b.PTS || page.SnapshotPTS >= historyIDEnd {
		return "", 0, b, ErrConflict
	}
	wanted := make(map[int64]bool, len(page.IDs))
	previous := b.BeforeID
	for _, id := range page.IDs {
		if id < 1 || id >= previous || !b.Mappings && (id != previous-1 || id <= b.ThroughID) {
			return "", 0, b, ErrConflict
		}
		wanted[id] = true
		previous = id
	}
	retry := false
	r := work.Rule
	for _, change := range result.Changes {
		id := change.Content.ID
		if !wanted[id] || change.Deleted || !change.Unreadable && change.Content.SourcePTS != page.SnapshotPTS {
			return "", 0, b, ErrConflict
		}
		delete(wanted, id)
		switch {
		case work.Side == ReconcileTarget:
			stale, err := s.observeTarget(ctx, tx, r, work.BotID, change, work.claimedAt)
			if err != nil {
				return "", 0, b, err
			}
			retry = retry || stale
		case change.Unreadable:
			// Telegram could no longer expose this message. Without an actual
			// delete update, preserve its target and mark existing mappings.
			if err := s.markSourceHistoryUnavailable(ctx, tx, work, id, page.SnapshotPTS); err != nil {
				return "", 0, b, err
			}
		default:
			if err := s.observeSource(ctx, tx, r, work.BotID, 0, change.Content, false); err != nil {
				return "", 0, b, err
			}
		}
	}
	if retry {
		return ReconciliationBackfill, work.PTS, b, nil
	}
	b.BeforeID = previous
	if !b.Mappings && b.BeforeID <= b.ThroughID+1 {
		b.Mappings, b.BeforeID = true, historyIDEnd
	}
	return ReconciliationBackfill, work.PTS, b, nil
}

func (s *Store) markSourceHistoryUnavailable(ctx context.Context, tx *database.TenantTx, work ReconciliationWork, id, pts int64) error {
	r := work.Rule
	m, err := getMapping(ctx, tx, r, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings
 SET sync_status='conflict',reason_code=?,lease_id='',updated_at=?,media_pending=FALSE,media_asset='',review_id=''
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND id=? AND bot_id=? AND source_chat_id=?
   AND source_deleted=FALSE AND source_pts<=? AND updated_at<? AND sync_status IN ('sent','pending','working','failed','blocked','awaiting_review','rejected')`,
		SourceHistoryUnavailable, s.now().UnixMilli(), r.Tenant, r.Community, r.ID, m.ID, work.BotID, r.SourceChat, pts, work.claimedAt)
	if err != nil || m.Status != reviewWaiting || m.ReviewID == "" {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	return s.invalidateReviews(ctx, tx, r, m.ReviewID)
}
