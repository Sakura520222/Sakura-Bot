// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-telegram/bot/models"
	"strings"
	"time"
)

type messageEntity struct {
	Kind   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	URL    string `json:"url"`
}

func (r *Runtime) pruneGuard(ctx context.Context) error {
	queries := []struct {
		q   string
		age time.Duration
	}{
		//nolint:tenantsql // Platform-wide retention, without reading tenant content.
		{`DELETE FROM managed_guard_cases WHERE status='clean' AND updated_at<?`, 48 * time.Hour},
		//nolint:tenantsql // Platform-wide retention, without reading tenant content.
		{`DELETE FROM managed_guard_cases WHERE updated_at<?`, 30 * 24 * time.Hour},
		//nolint:tenantsql // Platform-wide retention, without reading tenant content.
		{`DELETE FROM managed_guard_audit WHERE occurred_at<?`, 30 * 24 * time.Hour},
	}
	for _, x := range queries {
		if r.dialect == database.DialectMySQL {
			x.q += " LIMIT 2000"
		}
		if _, err := r.db.Raw().ExecContext(ctx, x.q, r.now().Add(-x.age).Unix()); err != nil {
			return err
		}
	}
	if r.flows != nil {
		//nolint:tenantsql // Retain member reports for the same window as their cases and audits.
		q := "DELETE FROM managed_guard_reports WHERE created_at<?"
		if r.dialect == database.DialectMySQL {
			q += " LIMIT 2000"
		}
		_, err := r.db.Raw().ExecContext(ctx, q, r.now().Add(-30*24*time.Hour).Unix())
		return err
	}
	return nil
}

func (r *Runtime) ManagedGuard() *managedguard.Store { return r.guard }

func (r *Runtime) routeGuard(ctx context.Context, updateID int64, m *message, edited bool) (string, string, task, error) {
	return r.routeGuardFor(ctx, updateID, m, edited, nil)
}
func (r *Runtime) routeGuardFor(ctx context.Context, updateID int64, m *message, edited bool, chat *tenant.ManagedChat) (string, string, task, error) {
	if m.Chat.ID >= 0 || m.ID <= 0 || m.Date <= 0 || m.From == nil || m.From.ID <= 0 || m.From.Bot || m.SenderChat != nil || m.GuestUser != nil || m.GuestChat != nil || m.BusinessID != "" {
		return "", "", task{}, nil
	}
	text, fields := m.Text, m.Entities
	if text == "" {
		text, fields = m.Caption, m.CaptionEntities
	}
	if text == "" && !edited || len(text) > 16<<10 {
		return "", "", task{}, nil
	}
	changed := m.Date
	if edited {
		changed = m.EditDate
		if changed < m.Date {
			return "", "", task{}, nil
		}
	}
	if chat == nil {
		var err error
		chat, err = r.repo.ResolveChatOwner(ctx, m.Chat.ID)
		if errors.Is(err, tenantstore.ErrNotFound) {
			return "", "", task{}, nil
		}
		if err != nil {
			return "", "", task{}, err
		}
	}
	if !chat.Enabled || string(chat.ChatType) != m.Chat.Type {
		return "", "", task{}, nil
	}
	if !edited && m.Forward == nil && m.ViaBot == nil && m.ReplyTo != nil && m.ReplyTo.ID > 0 && m.ReplyTo.Chat.ID == m.Chat.ID {
		cmd, mention, directed := strings.Cut(strings.TrimSpace(m.Text), "@")
		if cmd == "/guard_review" {
			if directed {
				_, name := r.Identity(ctx)
				if name == "" {
					return "", "", task{}, errors.New("Bot identity unavailable")
				}
				if !strings.EqualFold(name, mention) {
					return "", "", task{}, nil
				}
			}
			return "guard_review", chat.TenantID, task{User: m.From.ID, Asset: chat.ID, Community: chat.CommunityID, ChatID: m.Chat.ID, MessageID: m.ReplyTo.ID, Topic: m.Thread}, nil
		}
	}
	var spans []mtproto.EntitySpan
	for _, field := range fields[:min(100, len(fields))] {
		if (field.Kind != "url" && field.Kind != "text_link") || field.Offset < 0 || field.Length <= 0 || field.Offset > len(text) || field.Length > len(text)-field.Offset || len(field.URL) > 2048 {
			continue
		}
		kind := field.Kind
		if kind == "text_link" {
			kind = "text_url"
		}
		spans = append(spans, mtproto.EntitySpan{Kind: kind, Offset: field.Offset, Length: field.Length, URL: field.URL})
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID, CommunityID: chat.CommunityID, ActorID: "bot:" + r.account})
	observe := r.guard.Observe
	if r.account == "main" {
		observe = r.guard.ObserveWebhook
	}
	c, err := observe(ctx, *chat, managedguard.Message{ID: m.ID, Sender: m.From.ID, Bot: r.botID, Update: updateID, Published: m.Date, Changed: changed, Edited: edited, Text: text, Entities: spans})
	if errors.Is(err, managedguard.ErrAsset) {
		return "", "", task{}, nil
	}
	if err != nil || c == nil {
		return "", "", task{}, err
	}
	return "guard", chat.TenantID, task{GuardCase: c.ID, MessageID: m.ID, ChatID: chat.TelegramChatID, Asset: chat.ID, Community: chat.CommunityID}, nil
}

// CanDelete verifies the main bot and the different delete rights for basic
// groups and supergroups. Misrouted or incomplete Telegram responses fail closed.
func CanDelete(m *models.ChatMember, botID int64, typ tenant.ChatType) bool {
	if m == nil {
		return false
	}
	if m.Type == models.ChatMemberTypeOwner {
		return m.Owner != nil && m.Owner.User != nil && m.Owner.User.ID == botID
	}
	a := m.Administrator
	return m.Type == models.ChatMemberTypeAdministrator && a != nil && a.User.ID == botID && (typ == tenant.ChatTypeGroup || typ == tenant.ChatTypeSupergroup && a.CanDeleteMessages)
}
func senderStatus(m *models.ChatMember, id int64) string {
	if m == nil {
		return "unverified"
	}
	switch m.Type {
	case models.ChatMemberTypeOwner:
		if m.Owner != nil && m.Owner.User != nil && m.Owner.User.ID == id {
			return "exempt"
		}
	case models.ChatMemberTypeAdministrator:
		if m.Administrator != nil && m.Administrator.User.ID == id {
			return "exempt"
		}
	case models.ChatMemberTypeMember:
		if m.Member != nil && m.Member.User != nil && m.Member.User.ID == id && !m.Member.User.IsBot {
			return ""
		}
	case models.ChatMemberTypeRestricted:
		if m.Restricted != nil && m.Restricted.User != nil && m.Restricted.User.ID == id && m.Restricted.IsMember && !m.Restricted.User.IsBot {
			return ""
		}
	}
	return "unverified"
}
func rejected(err error) bool {
	var api *tg.BotAPIError
	var netErr *tg.NetworkAPIError
	return !errors.As(err, &netErr) && errors.As(err, &api) && (api.ErrorCode == 400 || api.ErrorCode == 403)
}
func (r *Runtime) members(ctx context.Context, chat tenant.ManagedChat, sender int64) (string, error) {
	self, err := r.api.GetChatMember(ctx, r.token, chat.TelegramChatID, r.botID)
	if rejected(err) {
		return "denied", nil
	}
	if err != nil {
		return "", err
	}
	if !CanDelete(self, r.botID, chat.ChatType) {
		return "denied", nil
	}
	member, err := r.api.GetChatMember(ctx, r.token, chat.TelegramChatID, sender)
	if rejected(err) {
		return "unverified", nil
	}
	if err != nil {
		return "", err
	}
	return senderStatus(member, sender), nil
}

func (r *Runtime) moderate(ctx, queueCtx context.Context, e entry) error {
	chat, err := r.repo.ResolveChatOwner(ctx, e.body.ChatID)
	if errors.Is(err, tenantstore.ErrNotFound) {
		return r.finish(queueCtx, e, "done")
	}
	if err != nil {
		return r.retry(queueCtx, e)
	}
	if r.guard == nil || r.customOwner != "" || chat.ID != e.body.Asset || chat.CommunityID != e.body.Community || chat.TenantID != e.tenant || !chat.Enabled {
		return r.finish(queueCtx, e, "done")
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: e.tenant, CommunityID: e.body.Community, ActorID: "bot:" + r.account})
	c, err := r.guard.Pending(ctx, *chat, e.body.GuardCase, e.body.MessageID, r.botID, e.id)
	if err != nil {
		return r.retry(queueCtx, e)
	}
	if c == nil {
		return r.finish(queueCtx, e, "done")
	}
	wait, err := r.reserveSend(ctx, e.tenant, chat.TelegramChatID, ratelimit.PrioritySafety, 1)
	if err != nil {
		return r.retry(queueCtx, e)
	}
	if wait > 0 {
		return r.deferEntry(queueCtx, e, wait, false)
	}
	status, err := r.members(ctx, *chat, c.Sender)
	if err == nil {
		err = r.guard.Complete(ctx, *chat, *c, func() (string, error) {
			if status != "" {
				return status, nil
			}
			call, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
			var ok bool
			err := r.api.CallMethod(call, r.token, "deleteMessage", map[string]int64{"chat_id": chat.TelegramChatID, "message_id": c.MessageID}, &ok)
			if rejected(err) {
				var api *tg.BotAPIError
				if errors.As(err, &api) && api.ErrorCode == 400 && strings.Contains(strings.ToLower(api.Description), "message to delete not found") {
					return "absent", nil
				}
				return "denied", nil
			}
			if err != nil {
				return "", err
			}
			if !ok {
				return "", errors.New("unconfirmed Telegram deletion")
			}
			return "deleted", nil
		})
	}
	if err == nil || errors.Is(err, managedguard.ErrAsset) {
		return r.finish(queueCtx, e, "done")
	}
	var flood *tg.RetryAfterError
	if errors.As(err, &flood) {
		delay := max(time.Second, time.Duration(min(flood.RetryAfter, 86400)*float64(time.Second)))
		if err := r.floodWait(queueCtx, chat.TelegramChatID, delay); err != nil {
			return err
		}
		return r.deferEntry(queueCtx, e, delay, true)
	}
	return r.retry(queueCtx, e)
}
