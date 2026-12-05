// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package knowledgearchive

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type VerifiedIndexHistory struct {
	Since, MainBotID, EnrollmentRevision, Generation int64
	DeviceID                                         string
	// Canonical observations fetched by the server's independent verifier.
	// Relay-submitted text or protected/unknown content is never accepted.
	Items []Mutation
}
type historyKey struct {
	generation, bot, grant int64
	actor                  string
}

func (s *Store) historyEnrollment(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat) (historyKey, error) {
	var h historyKey
	r, e := tx.QueryRowContext(ctx, `SELECT e.started_at,e.main_bot_id,e.revision,e.creator_user_id FROM channel_index_enrollments e
 JOIN communities c ON c.id=e.community_id AND c.tenant_id=e.tenant_id JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
 WHERE e.tenant_id=? AND e.community_id=? AND e.managed_chat_id=? AND e.telegram_chat_id=? AND e.enabled=TRUE FOR SHARE`, chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID)
	if e == nil {
		e = r.Scan(&h.generation, &h.bot, &h.grant, &h.actor)
	}
	return h, e
}
func historyScope(chat tenant.ManagedChat, gen, msg int64) []any {
	return []any{chat.TenantID, chat.CommunityID, chat.ID, gen, msg}
}

const lockedHistoryProof = `SELECT source_revision FROM channel_index_verified_history
	WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND generation=? AND telegram_message_id=? FOR UPDATE`

// Live changes to older posts can be captured while the archive is off only
// when the enrolled owner explicitly imported that individual message.
func verifiedHistoryUpdates(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, id int64) (bool, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_index_enrollments e
		JOIN channel_index_verified_history h ON h.tenant_id=e.tenant_id AND h.community_id=e.community_id AND h.managed_chat_id=e.managed_chat_id
		  AND h.main_bot_id=e.main_bot_id AND h.generation=e.started_at
		JOIN private_knowledge_sources s ON s.tenant_id=h.tenant_id AND s.community_id=h.community_id AND s.managed_chat_id=h.managed_chat_id AND s.telegram_message_id=h.telegram_message_id
		WHERE e.tenant_id=? AND e.community_id=? AND e.managed_chat_id=? AND e.telegram_chat_id=? AND e.enabled=TRUE
		  AND h.telegram_message_id=? AND h.source_revision>0 AND s.deleted=FALSE)`, chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID, id)
	if err != nil {
		return false, err
	}
	var accepted bool
	err = row.Scan(&accepted)
	return accepted, err
}

// ImportVerifiedIndexHistory is part of the caller's device lease, independent
// verification and cursor transaction. It does not enable the private archive,
// authorize group evidence, publish a Wiki page, or overwrite existing text.
func (s *Store) ImportVerifiedIndexHistory(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, in VerifiedIndexHistory) (int, error) {
	if e := validateChat(ctx, chat); e != nil {
		return 0, e
	}
	actor, e := tenant.RequireContext(ctx)
	if e != nil {
		return 0, e
	}
	if tx == nil || tx.TenantID() != chat.TenantID || tx.CommunityID() != chat.CommunityID || in.Since <= 0 || in.MainBotID <= 0 || in.Generation <= 0 || in.EnrollmentRevision <= 0 || len(in.DeviceID) != 32 || len(in.Items) > 100 {
		return 0, ErrInvalidMutation
	}
	if _, e := hex.DecodeString(in.DeviceID); e != nil {
		return 0, ErrInvalidMutation
	}
	seen := make(map[int64]bool, len(in.Items))
	for _, m := range in.Items {
		if m.MessageID <= 0 || seen[m.MessageID] || m.Deleted || !m.ProtectionKnown || m.Protected || m.PublishedAt < in.Since || m.ChangedAt < m.PublishedAt || strings.TrimSpace(m.Text) == "" || len(m.Text) > vectorstore.MaxTextBytes || !utf8.ValidString(m.Text) {
			return 0, ErrInvalidMutation
		}
		seen[m.MessageID] = true
	}
	if e := s.lockChat(ctx, tx, chat); e != nil {
		return 0, e
	}
	h, e := s.historyEnrollment(ctx, tx, chat)
	if errors.Is(e, sql.ErrNoRows) || e == nil && (h.generation != in.Generation || h.bot != in.MainBotID || h.grant != in.EnrollmentRevision || actor.ActorID == "" || actor.ActorID != h.actor || actor.CommunityID != chat.CommunityID) {
		return 0, channelindex.ErrConflict
	}
	if e != nil {
		return 0, e
	}
	if len(in.Items) == 0 {
		return 0, nil
	}
	state, exists, e := readStateQuery(ctx, tx, chat, " FOR UPDATE")
	if e != nil {
		return 0, e
	}
	if !exists {
		_, e = tx.ExecContext(ctx, `INSERT INTO private_knowledge_archives(tenant_id,community_id,managed_chat_id,enabled,enabled_since,revision) VALUES(?,?,?,FALSE,0,0)`, chat.TenantID, chat.CommunityID, chat.ID)
		if e != nil {
			return 0, e
		}
	}
	next := state.Revision + 1
	changed := 0
	for _, m := range in.Items {
		ok, e := s.verifyHistorySource(ctx, tx, chat, in, m, next)
		if e != nil {
			return 0, e
		}
		if ok {
			changed++
		}
	}
	if changed > 0 {
		_, e = tx.ExecContext(ctx, "UPDATE private_knowledge_archives SET revision=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=?", next, chat.TenantID, chat.CommunityID, chat.ID)
	}
	return changed, e
}
func (s *Store) verifyHistorySource(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, in VerifiedIndexHistory, m Mutation, next int64) (bool, error) {
	args := historyScope(chat, in.Generation, m.MessageID)
	var existing int64
	row, e := tx.QueryRowContext(ctx, lockedHistoryProof, args...)
	if e == nil {
		e = row.Scan(&existing)
	}
	hasProof := e == nil
	if hasProof && existing == 0 {
		return false, nil
	} // A protected update barred this message in this generation.
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return false, e
	}
	var sourceRevision, published, changedAt int64
	var body string
	var deleted, groupProof bool
	row, e = tx.QueryRowContext(ctx, `SELECT s.revision,s.published_at,s.deleted,s.content,COALESCE(clock.changed_at,s.published_at),
 EXISTS(SELECT 1 FROM assistant_source_permissions a WHERE a.tenant_id=s.tenant_id AND a.community_id=s.community_id AND a.managed_chat_id=s.managed_chat_id AND a.telegram_message_id=s.telegram_message_id AND a.revision=s.revision)
 FROM private_knowledge_sources s LEFT JOIN private_knowledge_source_clocks clock ON clock.tenant_id=s.tenant_id AND clock.community_id=s.community_id AND clock.managed_chat_id=s.managed_chat_id AND clock.telegram_message_id=s.telegram_message_id
 WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND s.telegram_message_id=? FOR UPDATE`, chat.TenantID, chat.CommunityID, chat.ID, m.MessageID)
	if e == nil {
		e = row.Scan(&sourceRevision, &published, &deleted, &body, &changedAt, &groupProof)
	}
	if errors.Is(e, sql.ErrNoRows) {
		// Persist only the canonical, independently fetched version. Its protection
		// proof belongs to the index grant, not to the shared/Wiki permission table.
		copy := m
		copy.ProtectionKnown = false
		inserted, err := applyMutation(ctx, tx, chat, State{Enabled: true, EnabledSince: in.Since}, next, 0, 0, copy)
		if err != nil || !inserted {
			return false, err
		}
		sourceRevision = next
	} else if e != nil {
		return false, e
	} else if deleted || body != m.Text || published != m.PublishedAt || changedAt > m.ChangedAt || hasProof && existing == sourceRevision {
		return false, nil // A delayed page cannot replace an edit, a tombstone or a newer proof.
	} else if published >= (in.Generation+999)/1000 && groupProof && !hasProof {
		return false, nil // Already visible through the ordinary live-source route.
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO channel_index_verified_history(tenant_id,community_id,managed_chat_id,generation,telegram_message_id,main_bot_id,enrollment_revision,source_revision,projection_revision,published_at,device_id,verified_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE enrollment_revision=VALUES(enrollment_revision),source_revision=VALUES(source_revision),projection_revision=VALUES(projection_revision),published_at=VALUES(published_at),device_id=VALUES(device_id),verified_at=VALUES(verified_at)`,
		append(args, in.MainBotID, in.EnrollmentRevision, sourceRevision, next, m.PublishedAt, in.DeviceID, s.now().UnixMilli())...)
	if e != nil {
		return false, e
	}
	if e = channelindex.QueueProjectionRevision(ctx, tx, chat, in.Generation, m.MessageID, next); e != nil {
		return false, e
	}
	return true, nil
}

// BlockTelegramEvidence may precede its edit or even the first historical
// insert. The zero-revision barrier survives both, including after a restart.
// It never broadens an old grant if Telegram later lifts protection.
func (s *Store) blockVerifiedIndexHistory(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, id int64) error {
	h, e := s.historyEnrollment(ctx, tx, chat)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	args := historyScope(chat, h.generation, id)
	row, e := tx.QueryRowContext(ctx, lockedHistoryProof, args...)
	if e != nil {
		return e
	}
	var previous int64
	e = row.Scan(&previous)
	if errors.Is(e, sql.ErrNoRows) {
		_, e = tx.ExecContext(ctx, `INSERT INTO channel_index_verified_history(tenant_id,community_id,managed_chat_id,generation,telegram_message_id,main_bot_id,enrollment_revision,source_revision,projection_revision,published_at,device_id,verified_at)
 VALUES(?,?,?,?,?,?,?,0,0,0,'',?)`, append(args, h.bot, h.grant, s.now().UnixMilli())...)
		return e
	}
	if e != nil || previous == 0 {
		return e
	}
	state, exists, e := readStateQuery(ctx, tx, chat, " FOR UPDATE")
	if e != nil {
		return e
	}
	if !exists {
		return ErrArchiveChatUnavailable
	}
	next := state.Revision + 1
	_, e = tx.ExecContext(ctx, `UPDATE channel_index_verified_history SET source_revision=0,projection_revision=?
		WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND generation=? AND telegram_message_id=?`, append([]any{next}, args...)...)
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, "UPDATE private_knowledge_archives SET revision=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=?", next, chat.TenantID, chat.CommunityID, chat.ID)
	if e != nil {
		return e
	}
	return channelindex.QueueProjectionRevision(ctx, tx, chat, h.generation, id, next)
}
