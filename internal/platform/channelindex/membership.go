// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package channelindex

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// MainMembershipChange comes only from the registered main Bot's authenticated
// my_chat_member update, never from a device, end-user HTTP request or chat_member.
type MainMembershipChange struct {
	MainBotID, ChatID, Date, UpdateID int64
	WasAdmin, IsAdmin                 bool
}

type membershipClock struct{ revision, started, verified, updated, eventAt, updateID int64 }

func (s *Store) readMembershipClock(ctx context.Context, q querier, chat tenant.ManagedChat, bot int64, write bool) (membershipClock, error) {
	var c membershipClock
	err := q.QueryRowContext(ctx, `SELECT e.revision,e.started_at,e.verified_at,e.updated_at,e.membership_event_at,e.membership_update_id
 FROM channel_index_enrollments e JOIN managed_chats m ON m.id=e.managed_chat_id AND m.tenant_id=e.tenant_id AND m.community_id=e.community_id AND m.telegram_chat_id=e.telegram_chat_id
 JOIN communities c ON c.id=m.community_id AND c.tenant_id=m.tenant_id JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
 WHERE e.tenant_id=? AND e.community_id=? AND e.managed_chat_id=? AND e.telegram_chat_id=? AND e.main_bot_id=? AND e.enabled=TRUE AND m.enabled=TRUE AND m.chat_type='channel'`+s.lock(write),
		chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID, bot).Scan(&c.revision, &c.started, &c.verified, &c.updated, &c.eventAt, &c.updateID)
	return c, err
}

func (c membershipClock) accepts(v MainMembershipChange) bool {
	// Telegram timestamps have one-second resolution. An update_id can start
	// a new sequence after a week offline, so use it only within one second.
	return v.Date >= max(c.started, c.verified)/1000 && (v.Date > c.eventAt || v.Date == c.eventAt && v.UpdateID > c.updateID)
}

// ObserveMainMembership commits the ordering watermark and any suspension in
// one transaction. Telegram may deliver both a loss and a later promotion out
// of order. A promotion from a non-admin state proves that this same grant was
// interrupted if it occurred strictly after its most recent owner proof.
func (s *Store) ObserveMainMembership(ctx context.Context, chat tenant.ManagedChat, v MainMembershipChange, liveAdmin func(context.Context, int64, int64) (bool, error)) error {
	tc, e := tenant.RequireContext(ctx)
	if e != nil || tc.TenantID != chat.TenantID || tc.CommunityID != chat.CommunityID || chat.ID == "" || chat.ChatType != tenant.ChatTypeChannel || chat.TelegramChatID != v.ChatID || v.ChatID >= 0 || v.MainBotID <= 0 || v.Date <= 0 || v.UpdateID <= 0 {
		return ErrInvalid
	}
	before, e := s.readMembershipClock(ctx, s.db, chat, v.MainBotID, false)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if !before.accepts(v) {
		return nil
	}
	grantSecond := max(before.started, before.verified) / 1000
	suspend := !v.IsAdmin || !v.WasAdmin && v.Date > grantSecond
	if !v.IsAdmin && v.Date == grantSecond {
		// A delayed loss in the grant's own second cannot establish which
		// came first. Only verified current loss may invalidate that grant.
		if liveAdmin == nil {
			return ErrUnavailable
		}
		call, cancel := context.WithTimeout(ctx, 5*time.Second)
		admin, err := liveAdmin(call, v.ChatID, v.MainBotID)
		cancel()
		if err != nil {
			return err
		}
		suspend = !admin
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	head, e := s.readMembershipClock(ctx, tx, chat, v.MainBotID, true)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	if !head.accepts(v) {
		return nil
	}
	if head.revision != before.revision || head.started != before.started || head.verified != before.verified {
		return ErrConflict
	}
	update := `UPDATE channel_index_enrollments SET membership_event_at=?,membership_update_id=?
		WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_chat_id=? AND main_bot_id=? AND revision=? AND enabled=TRUE`
	args := []any{v.Date, v.UpdateID}
	if suspend {
		update = `UPDATE channel_index_enrollments SET membership_event_at=?,membership_update_id=?,
			enabled=FALSE,public_consent=FALSE,public_username='',public_since=0,revision=revision+1,updated_by='system',updated_at=?
			WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_chat_id=? AND main_bot_id=? AND revision=? AND enabled=TRUE`
		args = append(args, max(s.now().UnixMilli(), head.updated+1))
	}
	args = append(args, chat.TenantID, chat.CommunityID, chat.ID, v.ChatID, v.MainBotID, head.revision)
	res, e := tx.ExecContext(ctx, update, args...)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return ErrConflict
	}
	if suspend {
		if e = audit.AppendTenantTx(ctx, tx, audit.Entry{Action: "channel_index.membership_suspend", Actor: "system", Target: chat.ID, Success: true}); e != nil {
			return e
		}
	}
	return tx.Commit()
}
