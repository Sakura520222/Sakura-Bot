// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func IsNativeAgentStart(m *mtproto.IncomingMessage) bool {
	if m == nil || !m.IsPrivate || m.IsOut || m.ChatID <= 0 {
		return false
	}
	parts := strings.Fields(m.Text)
	return len(parts) == 2 && parts[0] == "/start" && strings.HasPrefix(parts[1], "ag_")
}

func IsNativeManagedAppealMessage(m *mtproto.IncomingMessage) bool {
	return m != nil && m.IsPrivate && !m.IsOut && m.ChatID > 0 && m.ChatID == m.SenderID &&
		!m.Sender.IsBot && !IsNativeAgentStart(m) &&
		(managedAppealStartAsset(m.Text) != "" || m.ReplyToMsgID > 0)
}

func nativeAppealMessage(m *mtproto.IncomingMessage) *message {
	msg := nativeMessage(m)
	if m.Media != nil {
		kind := m.Media.Kind
		if kind == "gif" {
			kind = "animation"
		}
		msg.nativeAppealMedia = managedguard.AppealAttachment{Kind: kind, File: m.Media.BotFileID()}
	}
	return msg
}

// ClaimsNativeManagedAppeal keeps managed applicant DMs out of legacy private
// consumers. If the prompt was already used, the native receipt still pins the
// message to the managed flow.
func (r *Runtime) ClaimsNativeManagedAppeal(ctx context.Context, m *mtproto.IncomingMessage) (bool, error) {
	if r.account != "main-native" || !IsNativeManagedAppealMessage(m) {
		return false, nil
	}
	claimed, _, _, _, err := r.routeManagedAppeal(ctx, nativeAppealMessage(m))
	if err != nil || claimed {
		return claimed, err
	}
	return r.hasNativeAppealReceipt(ctx, m)
}

func (r *Runtime) hasNativeAppealReceipt(ctx context.Context, m *mtproto.IncomingMessage) (bool, error) {
	key := nativeMessageDigest(m, false)
	var found int
	//nolint:tenantsql // Resolve only a Bot-bound receipt's existence before its tenant is known. The digest binds the private peer and message ID.
	err := r.db.Raw().QueryRowContext(ctx, `SELECT 1 FROM mtproto_ingress_receipts WHERE bot_id=? AND event_hash=? AND asset_id<>''`, r.botID, key[:]).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// AcceptNativeManagedAppeal classifies a private event and persists its tenant
// receipt and inbox entry before the caller can pass it to legacy handlers.
func (r *Runtime) AcceptNativeManagedAppeal(ctx context.Context, m *mtproto.IncomingMessage) (bool, error) {
	if r.account != "main-native" || !IsNativeManagedAppealMessage(m) {
		return false, nil
	}
	claimed, kind, tid, job, err := r.routeManagedAppeal(ctx, nativeAppealMessage(m))
	if err != nil {
		return claimed, err
	}
	if !claimed {
		return r.hasNativeAppealReceipt(ctx, m)
	}
	if kind == "" || m.Date.IsZero() {
		return true, nil
	}
	return true, r.nativeEvent(ctx, tid, job.Asset, nativeMessageDigest(m, false), func(id int64) error {
		return r.enqueueTask(ctx, r.account, id, kind, tid, job)
	})
}

func nativeMessage(m *mtproto.IncomingMessage) *message {
	replyPeer, thread, business := m.BotReplyContext()
	out := &message{ID: int64(m.ID), Date: m.Date.Unix(), Text: m.Text, Thread: thread, Protected: m.ProtectedContent}
	if business {
		out.BusinessID = "business"
	}
	out.Chat.ID = m.ChatID
	switch {
	case m.IsPrivate:
		out.Chat.Type = "private"
	case m.IsBroadcast:
		out.Chat.Type = "channel"
	case m.IsSupergroup:
		out.Chat.Type = "supergroup"
	case m.IsBasicGroup:
		out.Chat.Type = "group"
	}
	if m.EditDate != nil {
		out.EditDate = m.EditDate.Unix()
	}
	if m.SenderID > 0 {
		out.From = &struct {
			ID  int64 `json:"id"`
			Bot bool  `json:"is_bot"`
		}{m.SenderID, m.Sender.IsBot}
	}
	if m.FwdFrom != nil {
		out.Forward = &struct{}{}
	}
	if m.ViaBotID != 0 {
		out.ViaBot = &struct{}{}
	}
	if m.SenderChatID != 0 {
		out.SenderChat = &struct{}{}
	}
	if m.GuestCallerID != 0 {
		out.GuestUser = &struct{}{}
	}
	if m.ReplyToMsgID > 0 {
		out.ReplyTo = &struct {
			ID   int64 `json:"message_id"`
			Chat struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		}{ID: int64(m.ReplyToMsgID)}
		out.ReplyTo.Chat.ID = replyPeer
	}
	for _, e := range m.Entities {
		kind := e.Kind
		if kind == "text_url" {
			kind = "text_link"
		}
		out.Entities = append(out.Entities, messageEntity{Kind: kind, Offset: e.Offset, Length: e.Length, URL: e.URL})
	}
	return out
}
func nativeMessageDigest(m *mtproto.IncomingMessage, edited bool) [32]byte {
	// Message IDs are stable inside a peer. Channel PTS distinguishes edits; in
	// a basic group Telegram supplies the edit date and the resulting content.
	var version any
	if edited {
		if m.ChannelPTS > 0 {
			version = m.ChannelPTS
		} else {
			var date int64
			if m.EditDate != nil {
				date = m.EditDate.Unix()
			}
			version = []any{date, m.Text, m.Entities}
		}
	}
	raw, _ := json.Marshal([]any{"message", m.ChatID, m.ID, edited, version})
	return sha256.Sum256(raw)
}

func (r *Runtime) nativeEvent(ctx context.Context, tid, asset string, key [32]byte, deliver func(int64) error) error {
	q := `INSERT INTO mtproto_ingress_receipts(bot_id,event_hash,tenant_id,asset_id,created_ms) VALUES(?,?,?,?,?)`
	if r.dialect == database.DialectMySQL {
		q += " ON DUPLICATE KEY UPDATE id=id"
	} else {
		q += " ON CONFLICT(bot_id,event_hash) DO NOTHING"
	}
	var number int64
	var done bool
	stored, e := r.withReceiptWrite(ctx, tid, false, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, q, r.botID, key[:], tid, asset, r.now().UnixMilli()); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT id,routed FROM mtproto_ingress_receipts WHERE bot_id=? AND event_hash=? AND tenant_id=? AND asset_id=?`,
			r.botID, key[:], tid, asset).Scan(&number, &done)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil || !stored || done {
		return e
	}
	// Delivery may acquire its own tenant and asset locks. The receipt is
	// already fenced and delivery's inbox insert rechecks tenant status.
	if e = deliver(number); e != nil {
		return e
	}
	_, e = r.db.Raw().ExecContext(ctx, `UPDATE mtproto_ingress_receipts SET routed=TRUE WHERE id=? AND bot_id=? AND tenant_id=? AND asset_id=?`, number, r.botID, tid, asset)
	return e
}
func (r *Runtime) agentEvent(ctx context.Context, u update, key [32]byte) error {
	if r.agents == nil {
		return nil
	}
	_, kind, tid, job, e := r.routeAgent(ctx, u)
	if e != nil || kind == "" || tid == "" {
		return e
	}
	return r.nativeEvent(ctx, tid, "", key, func(id int64) error { return r.enqueueTask(ctx, r.account, id, kind, tid, job) })
}

// NativeMessage is called solely from the existing main bot dispatcher. Its PTS-based
// private archive and MTProto binding handler stay with their original owners.
func (r *Runtime) NativeMessage(ctx context.Context, m *mtproto.IncomingMessage, edited, legacyGuard bool) error {
	if r.account != "main-native" || m == nil || m.ID <= 0 || m.Date.IsZero() {
		return nil
	}
	if m.IsPrivate {
		if !edited && IsNativeManagedAppealMessage(m) {
			_, err := r.AcceptNativeManagedAppeal(ctx, m)
			return err
		}
		if !edited && IsNativeAgentStart(m) {
			return r.agentEvent(ctx, update{Message: nativeMessage(m)}, nativeMessageDigest(m, false))
		}
		return nil
	}
	if m.ChatID >= 0 || !m.IsBroadcast && !m.IsSupergroup && !m.IsBasicGroup {
		return nil
	}
	chat, e := r.repo.ResolveChatOwner(ctx, m.ChatID)
	if errors.Is(e, tenantstore.ErrNotFound) {
		return nil
	}
	if e != nil {
		return e
	}
	if !chat.Enabled {
		return nil
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID, CommunityID: chat.CommunityID, ActorID: "bot:main"})
	if m.IsBroadcast {
		if r.distribution == nil || chat.ChatType != tenant.ChatTypeChannel {
			return nil
		}
		wanted, e := r.distribution.WantsNativeEvent(ctx, *chat, int64(m.ID), edited)
		if e != nil || !wanted {
			return e
		}
		c, ok := distribution.FromMTProto(m, edited)
		if !ok {
			return nil
		}
		return r.nativeEvent(ctx, chat.TenantID, chat.ID, nativeMessageDigest(m, edited), func(n int64) error { return r.distribution.Observe(ctx, *chat, r.botID, n, c, false) })
	}
	if r.flows != nil && !edited && !m.IsOut && !(legacyGuard && chat.TenantID == tenant.DefaultTenantID) {
		matched, kind, tid, j, e := r.routeSignal(ctx, update{Message: nativeMessage(m)}, chat)
		if matched {
			if e != nil || kind == "" {
				return e
			}
			return r.nativeEvent(ctx, chat.TenantID, chat.ID, nativeMessageDigest(m, false), func(n int64) error { return r.enqueueTask(ctx, r.account, n, kind, tid, j) })
		}
	}
	if r.guard == nil || m.IsOut || m.SenderID <= 0 || m.Sender.IsBot || m.SenderChatID != 0 || m.GuestCallerID != 0 || (legacyGuard && chat.TenantID == tenant.DefaultTenantID) {
		return nil
	}
	p, e := r.guard.Policy(ctx, *chat)
	if e != nil {
		return e
	}
	if p.Mode == "off" && !strings.HasPrefix(m.Text, "/guard_review") {
		return nil
	}
	return r.nativeEvent(ctx, chat.TenantID, chat.ID, nativeMessageDigest(m, edited), func(n int64) error {
		kind, tid, job, e := r.routeGuardFor(ctx, n, nativeMessage(m), edited, chat)
		if e != nil || kind == "" {
			return e
		}
		return r.enqueueTask(ctx, r.account, n, kind, tid, job)
	})
}

func IsNativeAgentCallback(ev mtproto.CallbackEvent) bool {
	data := ev.DataString()
	return ev.ChatID > 0 && ev.SenderID == ev.ChatID && (strings.HasPrefix(data, "ag_y_") || strings.HasPrefix(data, "ag_n_"))
}

func (r *Runtime) NativeCallback(ctx context.Context, ev mtproto.CallbackEvent, fetch func(context.Context, any, []int) ([]*mtproto.IncomingMessage, error)) error {
	data := ev.DataString()
	if r.account != "main-native" || r.agents == nil || fetch == nil || ev.QueryID == 0 || ev.MessageID <= 0 || ev.ChatID <= 0 || ev.ChatID != ev.SenderID || ev.Sender.IsBot || (!strings.HasPrefix(data, "ag_y_") && !strings.HasPrefix(data, "ag_n_")) {
		return nil
	}
	// The MTProto callback omits the original message. Read that exact message from
	// this main Bot before accepting a financial or administrative approval button.
	msgs, e := fetch(ctx, ev.ChatID, []int{ev.MessageID})
	if e != nil {
		return e
	}
	if len(msgs) != 1 || msgs[0] == nil {
		return nil
	}
	m := msgs[0]
	if m.ID != ev.MessageID || m.ChatID != ev.ChatID || !m.IsPrivate || !m.IsOut || (m.SenderID != 0 && m.SenderID != r.botID) || m.FwdFrom != nil || m.ViaBotID != 0 || m.SenderChatID != 0 || m.GuestCallerID != 0 {
		return nil
	}
	msg := nativeMessage(m)
	msg.From = &struct {
		ID  int64 `json:"id"`
		Bot bool  `json:"is_bot"`
	}{r.botID, true}
	cb := &agentCallback{ID: strconv.FormatInt(ev.QueryID, 10), Data: data, Message: msg}
	cb.From.ID = ev.SenderID
	identity, _ := json.Marshal([]any{"callback", ev.ChatID, ev.QueryID})
	return r.agentEvent(ctx, update{Callback: cb}, sha256.Sum256(identity))
}
