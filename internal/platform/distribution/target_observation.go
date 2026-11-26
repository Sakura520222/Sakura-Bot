// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

// observeTarget only affects mappings owned by this tenant, channel and bot.
// A reconciled page claimed before a successful delivery is read again.
func (s *Store) observeTarget(ctx context.Context, tx *database.TenantTx, tenantID, community, ruleID string,
	channel, bot int64, change ReconciliationChange, claimedAt int64,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+mapFields+` FROM forward_message_mappings
 WHERE tenant_id=? AND community_id=? AND (?='' OR rule_id=?) AND target_chat_id=? AND target_message_id=?
 AND bot_id=? AND applied_hash<>'' AND sync_status IN ('sent','pending','working','failed','blocked')`+s.lockSuffix(),
		tenantID, community, ruleID, ruleID, channel, change.Content.ID, bot)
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
		if _, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='conflict',reason_code=?,lease_id='',updated_at=?,media_pending=FALSE,media_asset=''
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND id=?`,
			reason, s.now().UnixMilli(), tenantID, community, m.RuleID, m.ID); err != nil {
			return false, err
		}
	}
	return retry, nil
}
