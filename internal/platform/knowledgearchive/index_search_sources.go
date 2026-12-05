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

// ChannelIndexSources keeps live and owner-verified historical evidence in the
// rank returned by the scoped lexical index. Historical authority is confined
// to this enrollment and cannot be used by ordinary AI or public readers.
func (s *Store) ChannelIndexSources(ctx context.Context, chat tenant.ManagedChat, version string, enrollmentRevision int64, limit int, candidates []Source) ([]Source, error) {
	if enrollmentRevision <= 0 || limit < 1 || limit > MaxPageSize || len(candidates) > MaxPageSize {
		return nil, ErrInvalidMutation
	}
	if len(candidates) == 0 {
		return nil, ErrNoSources
	}
	live, err := s.ChannelSources(ForTelegram(ctx), chat, version, true, limit, candidates)
	if err != nil && !errors.Is(err, ErrNoSources) {
		return nil, err
	}
	type ref struct{ message, revision int64 }
	verified := make(map[ref]Source, len(live))
	for _, item := range live {
		verified[ref{item.MessageID, item.Revision}] = item
	}
	result := make([]Source, 0, min(limit, len(candidates)))
	for _, candidate := range candidates {
		item, ok := verified[ref{candidate.MessageID, candidate.Revision}]
		if !ok {
			item, err = readIndexHistorySource(ctx, s.db, chat, version, enrollmentRevision, candidate, "")
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		result = append(result, item)
		if len(result) == limit {
			break
		}
	}
	if len(result) == 0 {
		return nil, ErrNoSources
	}
	return result, nil
}

func (s *Store) LockIndexHistorySource(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, version string, enrollmentRevision int64, candidate Source) error {
	suffix := ""
	if s.dialect == database.DialectMySQL {
		suffix = " FOR UPDATE"
	}
	_, err := readIndexHistorySource(ctx, tx, chat, version, enrollmentRevision, candidate, suffix)
	return err
}

func readIndexHistorySource(ctx context.Context, q rowQueryer, chat tenant.ManagedChat, version string, enrollmentRevision int64, candidate Source, suffix string) (Source, error) {
	if err := validateChat(ctx, chat); err != nil {
		return Source{}, err
	}
	if version == "" || enrollmentRevision <= 0 || candidate.MessageID <= 0 || candidate.Revision <= 0 {
		return Source{}, ErrInvalidMutation
	}
	row, err := q.QueryRowContext(ctx, `SELECT s.telegram_message_id,h.projection_revision,s.published_at,s.content
		FROM private_knowledge_sources s
		JOIN channel_index_verified_history h ON h.tenant_id=s.tenant_id AND h.community_id=s.community_id AND h.managed_chat_id=s.managed_chat_id
		AND h.telegram_message_id=s.telegram_message_id AND h.source_revision=s.revision
		JOIN channel_index_enrollments e ON e.tenant_id=h.tenant_id AND e.community_id=h.community_id AND e.managed_chat_id=h.managed_chat_id
		AND e.started_at=h.generation AND e.main_bot_id=h.main_bot_id AND e.enabled=TRUE
		JOIN managed_chats c ON c.tenant_id=e.tenant_id AND c.community_id=e.community_id AND c.id=e.managed_chat_id
		AND c.telegram_chat_id=e.telegram_chat_id AND c.enabled=TRUE AND c.chat_type='channel'
		JOIN private_knowledge_archives a ON a.tenant_id=s.tenant_id AND a.community_id=s.community_id AND a.managed_chat_id=s.managed_chat_id AND a.enabled=TRUE
		JOIN private_channel_ai_settings p ON p.tenant_id=s.tenant_id AND p.community_id=s.community_id AND p.managed_chat_id=s.managed_chat_id AND p.assistant_enabled=TRUE
		WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND s.telegram_message_id=? AND h.projection_revision=?
		AND e.telegram_chat_id=? AND e.revision=? AND p.version=? AND h.source_revision>0 AND s.deleted=FALSE AND s.content<>''`+suffix,
		chat.TenantID, chat.CommunityID, chat.ID, candidate.MessageID, candidate.Revision, chat.TelegramChatID, enrollmentRevision, version)
	if err != nil {
		return Source{}, err
	}
	var source Source
	err = row.Scan(&source.MessageID, &source.Revision, &source.PublishedAt, &source.Text)
	return source, err
}
