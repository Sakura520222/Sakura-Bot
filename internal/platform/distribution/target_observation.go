// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"errors"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Lock each rule before its mappings, as dispatch and review decisions do.
func (s *Store) observeLiveTarget(ctx context.Context, chat tenant.ManagedChat, bot int64, change ReconciliationChange) error {
	rows, err := s.scoped.QueryContext(ctx, `SELECT DISTINCT rule_id FROM forward_message_mappings
 WHERE tenant_id=? AND community_id=? AND target_chat_id=? AND target_message_id=? AND bot_id=? AND applied_hash<>''
 ORDER BY rule_id`, chat.TenantID, chat.CommunityID, chat.TelegramChatID, change.Content.ID, bot)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
			rule, err := s.locked(ctx, tx, chat.CommunityID, id)
			if errors.Is(err, ErrMissing) || err == nil && rule.TargetChat != chat.TelegramChatID {
				return nil
			}
			if err != nil {
				return err
			}
			_, err = s.observeTarget(ctx, tx, rule, bot, change, 0)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// observeTarget only affects mappings owned by this tenant, channel and bot.
// A reconciled page claimed before a successful delivery is read again.
func (s *Store) observeTarget(ctx context.Context, tx *database.TenantTx, rule Rule,
	bot int64, change ReconciliationChange, claimedAt int64,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+mapFields+` FROM forward_message_mappings
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND target_chat_id=? AND target_message_id=?
 AND bot_id=? AND applied_hash<>'' AND sync_status IN ('sent','pending','working','failed','blocked','awaiting_review','rejected')`+s.lockSuffix(),
		rule.Tenant, rule.Community, rule.ID, rule.TargetChat, change.Content.ID, bot)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var affected []Mapping
	retry := false
	for rows.Next() {
		m, err := scanMap(rows)
		if err != nil {
			return false, err
		}
		if !change.Deleted && !change.Unreadable {
			if TargetContentConflict(m.Applied, change.Content) != TargetChanged {
				continue
			}
			if claimedAt == 0 && change.Content.Changed > 0 && change.Content.Changed < m.AppliedAt/1000 {
				continue
			}
		}
		if claimedAt > 0 && m.AppliedAt >= claimedAt {
			retry = true
			continue
		}
		affected = append(affected, m)
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	if err = rows.Close(); err != nil {
		return false, err
	}
	reason := TargetChanged
	switch {
	case change.Deleted:
		reason = TargetRemoved
	case change.Unreadable:
		reason = TargetHistoryUnavailable
	}
	for _, m := range affected {
		if _, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='conflict',reason_code=?,lease_id='',updated_at=?,media_pending=FALSE,media_asset='',review_id=''
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND id=?`,
			reason, s.now().UnixMilli(), rule.Tenant, rule.Community, rule.ID, m.ID); err != nil {
			return false, err
		}
		if m.Status == reviewWaiting && m.ReviewID != "" {
			if err := s.invalidateReviews(ctx, tx, rule, m.ReviewID); err != nil {
				return false, err
			}
		}
	}
	return retry, nil
}
