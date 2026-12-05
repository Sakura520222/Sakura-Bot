// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func acceptClock(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, m Mutation, updateID, publishedAt int64, oldText string) (accept, exists bool, err error) {
	row, err := tx.QueryRowContext(ctx, `SELECT changed_at,bot_update_id FROM private_knowledge_source_clocks
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_message_id=?`, chat.TenantID, chat.CommunityID, chat.ID, m.MessageID)
	if err != nil {
		return false, false, err
	}
	var lastAt, lastID int64
	err = row.Scan(&lastAt, &lastID)
	if errors.Is(err, sql.ErrNoRows) {
		// Rows written before transport clocks have no edit date. A late
		// original post must not restore text overwritten by an earlier edit.
		return !(updateID > 0 && m.ChangedAt <= publishedAt && oldText != m.Text), false, nil
	}
	if err != nil {
		return false, false, err
	}
	if m.ChangedAt != lastAt {
		return m.ChangedAt > lastAt, true, nil
	}
	// Within the same second, use Bot API ordering for webhook copies. The
	// more precise MTProto PTS check already ran for two MTProto events.
	return lastID == 0 || updateID > lastID, true, nil
}

func saveClock(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, m Mutation, updateID int64, exists bool) error {
	if exists {
		_, err := tx.ExecContext(ctx, `UPDATE private_knowledge_source_clocks SET changed_at=?,bot_update_id=?
            WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_message_id=?`,
			m.ChangedAt, updateID, chat.TenantID, chat.CommunityID, chat.ID, m.MessageID)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO private_knowledge_source_clocks
        (tenant_id,community_id,managed_chat_id,telegram_message_id,changed_at,bot_update_id) VALUES (?,?,?,?,?,?)`,
		chat.TenantID, chat.CommunityID, chat.ID, m.MessageID, m.ChangedAt, updateID)
	return err
}

// AcceptWebhookSource checks current consent before any private text is stored
// in the retry queue. Apply checks these conditions again during consumption.
func (s *Store) AcceptWebhookSource(ctx context.Context, chat tenant.ManagedChat, m Mutation) (bool, error) {
	if err := validateChat(ctx, chat); err != nil {
		return false, err
	}
	state, exists, err := readState(ctx, s.db, chat)
	if err != nil {
		return false, err
	}
	if !state.Enabled && s.captureSince != nil && s.dialect == database.DialectMySQL {
		var admitted bool
		err = s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
			since, e := s.captureSince(ctx, tx, chat)
			if e != nil || since == 0 {
				return e
			}
			if m.PublishedAt < since {
				admitted, e = verifiedHistoryUpdates(ctx, tx, chat, m.MessageID)
				return e
			}
			admitted, e = acceptWebhookRow(ctx, tx, chat, m, State{Enabled: true, EnabledSince: since})
			return e
		})
		if err != nil || admitted {
			return admitted, err
		}
	}
	if !exists || (!state.Enabled && m.Text != "") {
		return false, err
	}
	return acceptWebhookRow(ctx, s.db, chat, m, state)
}

func acceptWebhookRow(ctx context.Context, q rowQueryer, chat tenant.ManagedChat, m Mutation, state State) (bool, error) {
	row, err := q.QueryRowContext(ctx, `SELECT deleted FROM private_knowledge_sources
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_message_id=?`, chat.TenantID, chat.CommunityID, chat.ID, m.MessageID)
	if err != nil {
		return false, err
	}
	var deleted bool
	err = row.Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return state.Enabled && m.PublishedAt >= state.EnabledSince, nil
	}
	return !deleted, err
}
