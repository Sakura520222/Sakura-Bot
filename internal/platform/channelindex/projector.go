// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package channelindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/channelsearch"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Projector writes the searchable copy of accepted archive revisions. The
// archive remains authoritative and authorizes each result before delivery.
type Projector struct {
	db        *database.PlatformDB
	index     *channelsearch.OpenSearch
	mainBotID int64
}

func NewProjector(db *database.PlatformDB, index *channelsearch.OpenSearch, mainBotID int64) *Projector {
	return &Projector{db: db, index: index, mainBotID: mainBotID}
}

type position struct{ revision, message int64 }

func (p position) before(other position) bool {
	return p.revision < other.revision || p.revision == other.revision && p.message < other.message
}

func (p *Projector) generation(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat) (int64, error) {
	var generation int64
	row, err := tx.QueryRowContext(ctx, `SELECT started_at FROM channel_index_enrollments
		WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_chat_id=? AND main_bot_id=? AND enabled=TRUE`,
		chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID, p.mainBotID)
	if err == nil {
		err = row.Scan(&generation)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return generation, err
}

func (p *Projector) CaptureSince(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat) (int64, error) {
	generation, err := p.generation(ctx, tx, chat)
	return (generation + 999) / 1000, err
}

// Observe is called in the archive's source transaction after permission and
// revision updates. It records work only for the current Main Bot enrollment.
func (p *Projector) Observe(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, message, revision int64, _ bool) error {
	generation, err := p.generation(ctx, tx, chat)
	if generation == 0 || err != nil {
		return err
	}
	return QueueProjectionRevision(ctx, tx, chat, generation, message, revision)
}

// QueueProjectionRevision advances the same per-asset projection cursor for
// live events and independently verified private history. The caller serializes
// allocation of revisions on the canonical archive and pins its enrollment.
func QueueProjectionRevision(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, generation, message, revision int64) error {
	if tx == nil || tx.TenantID() != chat.TenantID || generation <= 0 || message <= 0 || revision <= 0 {
		return ErrInvalid
	}
	now := time.Now().UnixMilli()
	var err error
	var previous int64
	var target position
	row, err := tx.QueryRowContext(ctx, `SELECT generation,target_revision,target_message_id FROM channel_index_projection
		WHERE tenant_id=? AND community_id=? AND managed_chat_id=? FOR UPDATE`,
		chat.TenantID, chat.CommunityID, chat.ID)
	if err == nil {
		err = row.Scan(&previous, &target.revision, &target.message)
	}
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, `INSERT INTO channel_index_projection
			(tenant_id,community_id,managed_chat_id,generation,cursor_revision,cursor_message_id,target_revision,target_message_id,lease_id,available_at,failures)
			VALUES (?,?,?,?,?,?,?,?,'',?,0)`, chat.TenantID, chat.CommunityID, chat.ID, generation, revision-1, int64(math.MaxInt64), revision, message, now)
		return err
	}
	if err != nil {
		return err
	}
	if previous != generation {
		_, err = tx.ExecContext(ctx, `UPDATE channel_index_projection SET generation=?,cursor_revision=?,cursor_message_id=?,
			target_revision=?,target_message_id=?,lease_id='',available_at=?,failures=0 WHERE tenant_id=? AND community_id=? AND managed_chat_id=?`,
			generation, revision-1, int64(math.MaxInt64), revision, message, now, chat.TenantID, chat.CommunityID, chat.ID)
		return err
	}
	if !target.before(position{revision, message}) {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE channel_index_projection SET target_revision=?,target_message_id=?,
		available_at=CASE WHEN lease_id='' THEN LEAST(available_at,?) ELSE available_at END
		WHERE tenant_id=? AND community_id=? AND managed_chat_id=?`,
		revision, message, now, chat.TenantID, chat.CommunityID, chat.ID)
	return err
}

func (p *Projector) Run(ctx context.Context, logger *slog.Logger) {
	delay := time.Duration(0)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		worked, err := p.processOne(ctx)
		delay = 2 * time.Second
		if worked && err == nil {
			delay = 150 * time.Millisecond
		}
		if err != nil && ctx.Err() == nil {
			logger.Warn("频道全文索引未完成投影", "error_type", fmt.Sprintf("%T", err))
		}
		timer.Reset(delay)
	}
}

func (p *Projector) processOne(ctx context.Context) (bool, error) {
	var scope channelsearch.Scope
	var from, target position
	var failures int
	now := time.Now().UnixMilli()
	row := p.db.Raw().QueryRowContext(ctx, `SELECT j.tenant_id,j.community_id,j.managed_chat_id,j.generation,j.cursor_revision,j.cursor_message_id,j.target_revision,j.target_message_id,j.failures
		FROM channel_index_projection j JOIN channel_index_enrollments e ON e.tenant_id=j.tenant_id AND e.community_id=j.community_id AND e.managed_chat_id=j.managed_chat_id
		JOIN managed_chats c ON c.tenant_id=j.tenant_id AND c.community_id=j.community_id AND c.id=j.managed_chat_id
		JOIN tenants t ON t.id=j.tenant_id AND t.status='active'
		WHERE j.available_at<=? AND (j.cursor_revision<j.target_revision OR (j.cursor_revision=j.target_revision AND j.cursor_message_id<j.target_message_id))
		AND e.enabled=TRUE AND e.started_at=j.generation AND e.main_bot_id=? AND c.enabled=TRUE AND c.chat_type='channel' AND c.telegram_chat_id=e.telegram_chat_id
		ORDER BY j.available_at,j.tenant_id,j.community_id,j.managed_chat_id LIMIT 1`, now, p.mainBotID)
	err := row.Scan(&scope.TenantID, &scope.CommunityID, &scope.AssetID, &scope.Generation, &from.revision, &from.message, &target.revision, &target.message, &failures)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: scope.TenantID, CommunityID: scope.CommunityID})
	store := p.db.Scoped()
	lease := database.NewUUIDv7Hex()
	result, err := store.ExecContext(ctx, `UPDATE channel_index_projection SET lease_id=?,available_at=?
		WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND generation=? AND available_at<=? AND cursor_revision=? AND cursor_message_id=?`,
		lease, now+60000, scope.TenantID, scope.CommunityID, scope.AssetID, scope.Generation, now, from.revision, from.message)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return false, err
	}
	work, cancel := context.WithTimeout(ctx, 25*time.Second)
	next, err := p.project(work, scope, from, target, lease)
	cancel()
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if err != nil {
		backoff := time.Second << min(failures+1, 8)
		_, markErr := store.ExecContext(ctx, `UPDATE channel_index_projection SET lease_id='',failures=failures+1,available_at=?
			WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND generation=? AND lease_id=?`,
			time.Now().Add(backoff).UnixMilli(), scope.TenantID, scope.CommunityID, scope.AssetID, scope.Generation, lease)
		return true, errors.Join(err, markErr)
	}
	_, err = store.ExecContext(ctx, `UPDATE channel_index_projection SET lease_id='',failures=0,available_at=?,cursor_revision=?,cursor_message_id=?
		WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND generation=? AND lease_id=?`,
		time.Now().UnixMilli(), next.revision, next.message, scope.TenantID, scope.CommunityID, scope.AssetID, scope.Generation, lease)
	return true, err
}

var sourceIdentifiers = regexp.MustCompile(`https?://[^\s<>"']+|@[a-zA-Z0-9_]+|#[\pL\pN_]+`)

func (p *Projector) project(ctx context.Context, scope channelsearch.Scope, from, target position, lease string) (position, error) {
	const batchSize = 64
	// Each ordered range has its own covering cursor index and page limit. A
	// proof-only change can project a new version of an older canonical row.
	// A subsequent live edit invalidates the old proof even when its original
	// publication predates enrollment.
	cutoff := (scope.Generation + 999) / 1000
	rows, err := p.db.Scoped().QueryContext(ctx, `SELECT page.telegram_message_id,page.revision,page.published_at,page.content
	FROM (
		(SELECT s.telegram_message_id,s.revision,s.published_at,
			CASE WHEN s.published_at>=? AND a.revision IS NOT NULL AND s.deleted=FALSE THEN s.content ELSE '' END AS content
		 FROM private_knowledge_sources s
		 LEFT JOIN assistant_source_permissions a ON a.tenant_id=s.tenant_id AND a.community_id=s.community_id AND a.managed_chat_id=s.managed_chat_id
		   AND a.telegram_message_id=s.telegram_message_id AND a.revision=s.revision
		 LEFT JOIN channel_index_verified_history h ON h.tenant_id=s.tenant_id AND h.community_id=s.community_id AND h.managed_chat_id=s.managed_chat_id
		   AND h.generation=? AND h.telegram_message_id=s.telegram_message_id
		 WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND s.published_at>0
		   AND (h.projection_revision IS NULL OR s.revision>h.projection_revision)
		   AND (s.published_at>=? OR h.projection_revision>0)
		   AND (s.revision>? OR (s.revision=? AND s.telegram_message_id>?))
		   AND (s.revision<? OR (s.revision=? AND s.telegram_message_id<=?))
		 ORDER BY s.revision,s.telegram_message_id LIMIT ?)
		UNION ALL
		(SELECT h.telegram_message_id,h.projection_revision AS revision,h.published_at,
			CASE WHEN h.source_revision>0 AND s.revision=h.source_revision AND s.deleted=FALSE THEN s.content ELSE '' END AS content
		 FROM channel_index_verified_history h
		 LEFT JOIN private_knowledge_sources s ON s.tenant_id=h.tenant_id AND s.community_id=h.community_id AND s.managed_chat_id=h.managed_chat_id
		   AND s.telegram_message_id=h.telegram_message_id
		 WHERE h.tenant_id=? AND h.community_id=? AND h.managed_chat_id=? AND h.generation=? AND h.main_bot_id=? AND h.published_at>0
		   AND (h.projection_revision>? OR (h.projection_revision=? AND h.telegram_message_id>?))
		   AND (h.projection_revision<? OR (h.projection_revision=? AND h.telegram_message_id<=?))
		 ORDER BY h.projection_revision,h.telegram_message_id LIMIT ?)
	) page
	WHERE EXISTS(SELECT 1 FROM channel_index_enrollments e
		 JOIN channel_index_projection j ON j.tenant_id=e.tenant_id AND j.community_id=e.community_id AND j.managed_chat_id=e.managed_chat_id
		 JOIN managed_chats c ON c.tenant_id=e.tenant_id AND c.community_id=e.community_id AND c.id=e.managed_chat_id
		 JOIN tenants t ON t.id=e.tenant_id AND t.status='active'
		 WHERE e.tenant_id=? AND e.community_id=? AND e.managed_chat_id=? AND e.enabled=TRUE AND e.main_bot_id=? AND e.started_at=?
		   AND j.lease_id=? AND j.generation=e.started_at AND c.enabled=TRUE AND c.chat_type='channel' AND c.telegram_chat_id=e.telegram_chat_id)
	ORDER BY page.revision,page.telegram_message_id LIMIT ?`,
		cutoff, scope.Generation, scope.TenantID, scope.CommunityID, scope.AssetID, cutoff,
		from.revision, from.revision, from.message, target.revision, target.revision, target.message, batchSize,
		scope.TenantID, scope.CommunityID, scope.AssetID, scope.Generation, p.mainBotID,
		from.revision, from.revision, from.message, target.revision, target.revision, target.message, batchSize,
		scope.TenantID, scope.CommunityID, scope.AssetID, p.mainBotID, scope.Generation, lease, batchSize)
	if err != nil {
		return from, err
	}
	defer rows.Close()
	next := from
	count := 0
	docs := make([]channelsearch.Document, 0, batchSize)
	for rows.Next() {
		doc := channelsearch.Document{Reference: channelsearch.Reference{Scope: scope}}
		if err := rows.Scan(&doc.MessageID, &doc.Revision, &doc.PublishedAt, &doc.Text); err != nil {
			return from, err
		}
		count++
		next = position{doc.Revision, doc.MessageID}
		doc.Deleted = doc.Text == ""
		for _, token := range sourceIdentifiers.FindAllString(doc.Text, 64) {
			if len(token) > 2048 {
				continue
			}
			if token[0] == '@' || token[0] == '#' {
				doc.Handles = append(doc.Handles, token)
			} else {
				doc.URLs = append(doc.URLs, token)
			}
		}
		docs = append(docs, doc)
	}
	if err := rows.Err(); err != nil {
		return from, err
	}
	if err := rows.Close(); err != nil {
		return from, err
	}
	if count < batchSize {
		next = target
	}
	partitions := make(map[string]bool)
	for _, doc := range docs {
		month := time.Unix(doc.PublishedAt, 0).UTC().Format("2006-01")
		if !partitions[month] {
			if err := p.index.EnsurePartition(ctx, doc.PublishedAt); err != nil {
				return from, err
			}
			partitions[month] = true
		}
	}
	if len(docs) != 0 {
		if err := p.index.Write(ctx, scope, docs); err != nil {
			return from, err
		}
	}
	return next, nil
}
