// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func ExternalMediaLimit(kind string) int64 {
	switch kind {
	case "photo":
		return 10 << 20
	case "video", "document", "audio", "animation", "voice", "sticker", "video_note":
		return storage.MaxForwardingMediaBytes
	default:
		return 0
	}
}

func SameSourceMedia(source, applied Content) bool {
	return source.Kind == applied.Kind && source.Media.Unique != "" &&
		source.Media.Unique == applied.Media.Origin && applied.Media.File != ""
}

// UsesOriginalMediaRelay selects MTProto staging when the batch contains an
// attachment larger than the Bot API can receive as multipart data.
func (b Batch) UsesOriginalMediaRelay() bool {
	r := b.Rule
	if r.Tenant != tenant.DefaultTenantID || r.Community != tenant.DefaultCommunityID ||
		r.External == nil || r.External.UserBot != OriginalUserBotID || r.ExternalNative() {
		return false
	}
	var oversized bool
	for _, item := range b.Items {
		limit := ExternalMediaLimit(item.Desired.Kind)
		if item.Deleted || limit == 0 || item.Desired.Media.Unique == "" {
			return false
		}
		oversized = oversized || item.Desired.Media.Size > limit && !SameSourceMedia(item.Desired, item.Applied)
	}
	return oversized
}

type ExternalMediaWork struct {
	Rule    Rule
	Mapping Mapping
}

// NextExternalMedia is called under the UserBot account lease. The final write
// checks both that lease and the current attachment identity.
func (s *Store) NextExternalMedia(ctx context.Context, account string, bot int64) (*ExternalMediaWork, error) {
	return s.nextExternalMedia(ctx, account, "", bot)
}

func (s *Store) NextEdgeMedia(ctx context.Context, device string, bot int64) (*ExternalMediaWork, error) {
	return s.nextExternalMedia(ctx, "", device, bot)
}

func (s *Store) nextExternalMedia(ctx context.Context, account, edge string, bot int64) (*ExternalMediaWork, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	if (account == "") == (edge == "") || bot <= 0 {
		return nil, ErrRule
	}
	var community, id string
	var msg int64
	row, err := s.scoped.QueryRowContext(ctx, `SELECT m.community_id,m.rule_id,m.source_message_id FROM forward_message_mappings m
 JOIN forwarding_rules r ON r.tenant_id=m.tenant_id AND r.community_id=m.community_id AND r.id=m.rule_id
 JOIN managed_chats t ON t.tenant_id=r.tenant_id AND t.community_id=r.community_id AND t.id=r.target_asset AND t.enabled=TRUE AND t.chat_type='channel'
 WHERE m.tenant_id=? AND (r.source_userbot=? OR r.source_edge=?) AND r.external_source IS NOT NULL AND r.enabled=TRUE AND m.bot_id=?
   AND m.media_pending=TRUE AND m.source_deleted=FALSE AND m.sync_status IN ('pending','working') AND m.due_at<=?
 ORDER BY m.due_at,m.source_message_id LIMIT 1`, tid, account, edge, bot, s.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	if err = row.Scan(&community, &id, &msg); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var work *ExternalMediaWork
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		r, err := s.locked(ctx, tx, community, id)
		if errors.Is(err, ErrMissing) {
			return nil
		}
		if err != nil {
			return err
		}
		if !r.Enabled || r.External == nil || r.External.UserBot != account || r.External.Edge != edge {
			return nil
		}
		m, err := getMapping(ctx, tx, r, msg)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now := s.now().UnixMilli()
		if m.Bot != bot || !pendingExternalMedia(m, now) {
			return nil
		}
		b := Batch{Rule: r, Items: []Mapping{m}, Publish: m.TargetID == 0}
		if b.Publish && m.Album != "" {
			b.Items, err = albumMappings(ctx, tx, r, m)
			if err != nil {
				return err
			}
			for _, item := range b.Items {
				if item.TargetID > 0 || item.Desired.Kind == "" || item.Status == "unknown" || item.Status == "sending" {
					// Preserve the delivery checks for a partially sent or unavailable album.
					b.Items = nil
					break
				}
				if item.Due > now && (item.Status == "pending" || item.Status == "working") {
					return nil
				}
			}
		}
		if filtered := b.FilterSource(); filtered.Status != "" {
			_, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status=?,reason_code=?,updated_at=?,lease_id=''
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=? AND source_deleted=FALSE
 AND (id=? OR (? AND source_grouped_id=? AND target_message_id=0)) AND sync_status IN ('pending','working')`,
				filtered.Status, filtered.Code, now, r.Tenant, r.Community, r.ID, bot, m.ID, b.Publish && m.Album != "", m.Album)
			return err
		}
		if s.originalMedia && b.UsesOriginalMediaRelay() {
			_, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings SET media_pending=FALSE,reason_code='',updated_at=?
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND bot_id=? AND source_deleted=FALSE AND media_pending=TRUE
 AND (id=? OR (? AND source_grouped_id=? AND target_message_id=0)) AND sync_status IN ('pending','working')`,
				now, r.Tenant, r.Community, r.ID, bot, m.ID, b.Publish && m.Album != "", m.Album)
			return err
		}
		work = &ExternalMediaWork{Rule: r, Mapping: m}
		return nil
	})
	return work, err
}

func pendingExternalMedia(m Mapping, now int64) bool {
	return m.MediaPending && !m.Deleted && (m.Status == "pending" || m.Status == "working") && m.Due <= now
}

func (s *Store) FinishExternalMedia(ctx context.Context, w ExternalMediaWork, object string, outcome Outcome, guard func(context.Context, *database.TenantTx) error) error {
	if guard == nil || w.Rule.External == nil {
		return ErrConflict
	}
	r := w.Rule
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: r.Tenant, CommunityID: r.Community})
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		current, err := s.locked(ctx, tx, r.Community, r.ID)
		if errors.Is(err, ErrMissing) {
			return nil
		}
		if err != nil {
			return err
		}
		if !current.Enabled || current.Revision != r.Revision || !sameExternalSource(r.External, current.External) {
			return nil
		}
		m, err := getMapping(ctx, tx, current, w.Mapping.SourceID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now := s.now()
		if !pendingExternalMedia(m, now.UnixMilli()) || m.ID != w.Mapping.ID || m.Bot != w.Mapping.Bot ||
			m.Desired.Kind != w.Mapping.Desired.Kind || m.Desired.Media.Unique != w.Mapping.Desired.Media.Unique {
			return nil
		}
		if err = guard(ctx, tx); err != nil {
			return err
		}
		status, reason := outcome.Status, outcome.Code
		attempts := m.Attempts
		needsMedia := status == "pending" || status == "failed"
		if object != "" {
			status, reason, attempts, needsMedia = "pending", "", 0, false
		} else if outcome.CountFailure {
			attempts++
			if attempts >= 8 && status == "pending" {
				status = "failed"
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET media_asset=?,media_pending=?,sync_status=?,reason_code=?,attempts=?,due_at=?,updated_at=?,lease_id=''
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND id=?`,
			object, needsMedia, status, reason, attempts, now.Add(outcome.Delay).UnixMilli(), now.UnixMilli(), r.Tenant, r.Community, r.ID, m.ID)
		return err
	})
}
