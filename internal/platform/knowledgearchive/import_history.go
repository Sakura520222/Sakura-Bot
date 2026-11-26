// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// ImportHistory adds missing text only. The caller holds its account/job fence
// in this transaction. Historical records do not trigger real-time publishing.
func (s *Store) ImportHistory(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, since int64, items []Mutation) (int, error) {
	return s.importTextHistory(ctx, tx, chat, since, items, "")
}

// ImportEdgeHistory records the device-attested origin of precisely the new revisions.
// A device signature cannot attest that Telegram supplied the submitted text.
func (s *Store) ImportEdgeHistory(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, since int64, items []Mutation, device string) (int, error) {
	if len(device) != 32 {
		return 0, ErrInvalidMutation
	}
	return s.importTextHistory(ctx, tx, chat, since, items, device)
}
func (s *Store) importTextHistory(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, since int64, items []Mutation, device string) (int, error) {
	if err := validateChat(ctx, chat); err != nil {
		return 0, err
	}
	if since <= 0 || len(items) > 100 {
		return 0, ErrInvalidMutation
	}
	if err := s.lockChat(ctx, tx, chat); err != nil {
		return 0, err
	}
	state, exists, err := readState(ctx, tx, chat)
	if err != nil {
		return 0, err
	}
	if !exists || !state.Enabled {
		return 0, ErrArchiveChatUnavailable
	}
	state.EnabledSince = since
	next := state.Revision + 1
	saved := 0
	for _, m := range items {
		if m.MessageID <= 0 || m.Deleted || m.PublishedAt < since || m.Text == "" || len(m.Text) > vectorstore.MaxTextBytes || !utf8.ValidString(m.Text) {
			continue
		}
		row, err := tx.QueryRowContext(ctx, `SELECT 1 FROM private_knowledge_sources WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_message_id=?`, chat.TenantID, chat.CommunityID, chat.ID, m.MessageID)
		if err != nil {
			return 0, err
		}
		var found int
		err = row.Scan(&found)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if ok, err := applyMutation(ctx, tx, chat, state, next, 0, 0, m); err != nil {
			return 0, err
		} else if ok {
			if device != "" {
				_, err = tx.ExecContext(ctx, `INSERT INTO edge_source_origins (tenant_id,community_id,managed_chat_id,telegram_message_id,revision,device_id) VALUES (?,?,?,?,?,?)`, chat.TenantID, chat.CommunityID, chat.ID, m.MessageID, next, device)
				if err != nil {
					return 0, err
				}
			}
			saved++
		}
	}
	if saved > 0 {
		_, err = tx.ExecContext(ctx, `UPDATE private_knowledge_archives SET revision=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=?`, next, chat.TenantID, chat.CommunityID, chat.ID)
	}
	return saved, err
}
