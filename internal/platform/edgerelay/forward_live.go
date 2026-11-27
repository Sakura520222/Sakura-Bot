// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgerelay

import (
	"context"
	"math"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
)

const MaxForwardHints = 128

type ForwardSource struct {
	Chat int64  `json:"telegram_chat_id,string"`
	Rule string `json:"rule_id"`
}

func (s *Store) ForwardSources(ctx context.Context, p Principal) ([]ForwardSource, error) {
	c := p.ctx(ctx)
	if err := s.available(c, p.Tenant); err != nil {
		return nil, err
	}
	sources := []ForwardSource{}
	err := s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		if _, err := s.lockDevice(c, tx, p); err != nil {
			return err
		}
		rows, err := tx.QueryContext(c, `SELECT src.telegram_chat_id,MIN(r.id) FROM forwarding_rules r
 JOIN external_source_chats src ON src.id=r.external_source AND src.tenant_id=r.tenant_id AND src.community_id=r.community_id
 JOIN managed_chats dst ON dst.id=r.target_asset AND dst.tenant_id=r.tenant_id AND dst.community_id=r.community_id
 WHERE r.tenant_id=? AND r.source_edge=? AND r.enabled=TRUE AND r.source_userbot IS NULL
 AND dst.enabled=TRUE AND dst.chat_type='channel'
 GROUP BY src.telegram_chat_id ORDER BY src.telegram_chat_id`, p.Tenant, p.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var source ForwardSource
			if err := rows.Scan(&source.Chat, &source.Rule); err != nil {
				return err
			}
			sources = append(sources, source)
		}
		return rows.Err()
	})
	return sources, err
}

func (s *Store) WakeForward(ctx context.Context, p Principal, bot int64, hints map[int64]int64, dist *distribution.Store) error {
	if len(hints) == 0 || len(hints) > MaxForwardHints || bot <= 0 {
		return ErrInput
	}
	for chat, pts := range hints {
		kind, _ := mtproto.ParseMarkedPeerID(chat)
		if kind != mtproto.PeerKindChannel || pts < 0 || pts > math.MaxInt32 {
			return ErrInput
		}
	}
	c := p.ctx(ctx)
	if err := s.available(c, p.Tenant); err != nil {
		return err
	}
	return edgeWorkError(dist.WakeEdgeSources(c, p.ID, bot, hints, func(c context.Context, tx *database.TenantTx) error {
		_, err := s.lockDevice(c, tx, p)
		return err
	}))
}
