// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"maps"
	"slices"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// WakeUserBotSources schedules authorized source rules from socket hints. A
// hint carries no message body and cannot change the committed channel cursor.
func (s *Store) WakeUserBotSources(ctx context.Context, account string, bot int64, hints map[int64]int64, guard func(context.Context, *database.TenantTx) error) error {
	return s.wakePublicSources(ctx, account, "", bot, hints, guard)
}

func (s *Store) WakeEdgeSources(ctx context.Context, device string, bot int64, hints map[int64]int64, guard func(context.Context, *database.TenantTx) error) error {
	return s.wakePublicSources(ctx, "", device, bot, hints, guard)
}

func (s *Store) wakePublicSources(ctx context.Context, account, edge string, bot int64, hints map[int64]int64, guard func(context.Context, *database.TenantTx) error) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if (account == "") == (edge == "") || bot <= 0 || guard == nil {
		return ErrRule
	}
	if len(hints) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(hints))
	now := s.now().UnixMilli()
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := guard(ctx, tx); err != nil {
			return err
		}
		for _, chat := range keys {
			pts := hints[chat]
			if chat >= 0 || pts < 0 {
				return ErrRule
			}
			// The original collector used to store the successful polling
			// interval in earliest_at. Its failed reads use a separate status.
			if _, err := tx.ExecContext(ctx, `UPDATE forward_reconciliation AS f
 SET wake_revision=wake_revision+1,
     due_at=CASE WHEN ? AND status='current' AND due_at>? THEN ?
       WHEN due_at>? AND due_at>earliest_at THEN
       CASE WHEN earliest_at>? THEN earliest_at ELSE ? END ELSE due_at END
 WHERE f.tenant_id=? AND f.bot_id=? AND f.side='source' AND (?=0 OR f.pts<?)
 AND EXISTS (
   SELECT 1 FROM forwarding_rules r
   JOIN external_source_chats src ON src.tenant_id=r.tenant_id AND src.community_id=r.community_id AND src.id=r.external_source
   JOIN managed_chats dst ON dst.tenant_id=r.tenant_id AND dst.community_id=r.community_id AND dst.id=r.target_asset AND dst.enabled=TRUE AND dst.chat_type='channel'
   WHERE r.tenant_id=f.tenant_id AND r.community_id=f.community_id AND r.id=f.rule_id
	     AND r.enabled=TRUE AND ((?<>'' AND r.source_userbot=?) OR (?<>'' AND r.source_edge=?))
	     AND src.telegram_chat_id=?
	 )`, account == OriginalUserBotID, now, now, now, now, now, tid, bot, pts, pts, account, account, edge, edge, chat); err != nil {
				return err
			}
		}
		return nil
	})
}
