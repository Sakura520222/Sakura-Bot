// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func indexAdminStatus(status string) (admin, known bool) {
	switch status {
	case "creator", "administrator":
		return true, true
	case "member", "restricted", "left", "kicked":
		return false, true
	default:
		return false, false
	}
}

func (r *Runtime) mainIndexMembership(ctx context.Context, u update) (string, string, task, error) {
	v := u.MyChatMember
	if r.account != "main" || r.customOwner != "" || v == nil || v.Date <= 0 || v.Chat.Type != "channel" || v.Chat.ID >= 0 || v.Old.User.ID != r.botID || v.New.User.ID != r.botID || !v.Old.User.Bot || !v.New.User.Bot {
		return "", "", task{}, nil
	}
	old, ok := indexAdminStatus(v.Old.Status)
	admin, known := indexAdminStatus(v.New.Status)
	if !ok || !known {
		return "", "", task{}, nil
	}
	chat, e := r.repo.ResolveChatOwner(ctx, v.Chat.ID)
	if errors.Is(e, tenantstore.ErrNotFound) {
		return "", "", task{}, nil
	}
	if e != nil {
		return "", "", task{}, e
	}
	if !chat.Enabled || chat.ChatType != tenant.ChatTypeChannel || chat.TelegramChatID != v.Chat.ID {
		return "", "", task{}, nil
	}
	if u.pin != nil && (u.pin.RejectHosted || u.pin.Chat != v.Chat.ID || u.pin.Tenant != chat.TenantID || u.pin.Community != chat.CommunityID || u.pin.Asset != chat.ID) {
		return "", "", task{}, nil
	}
	scoped := tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID, CommunityID: chat.CommunityID, ActorID: "system"})
	event := channelindex.MainMembershipChange{ChatID: v.Chat.ID, MainBotID: r.botID, Date: v.Date, UpdateID: u.ID, WasAdmin: old, IsAdmin: admin}
	store := channelindex.New(r.db, r.dialect)
	if e = store.ObserveMainMembership(scoped, *chat, event, r.liveIndexBotAdmin); e != nil {
		return "", "", task{}, e
	}
	return "index_membership", chat.TenantID, task{Asset: chat.ID, Community: chat.CommunityID, ChatID: chat.TelegramChatID}, nil
}

func (r *Runtime) liveIndexBotAdmin(ctx context.Context, peer, bot int64) (bool, error) {
	if r.api == nil || bot != r.botID || r.account != "main" || r.customOwner != "" {
		return false, channelindex.ErrUnavailable
	}
	var m memberState
	e := r.api.CallMethod(ctx, r.token, "getChatMember", map[string]int64{"chat_id": peer, "user_id": bot}, &m)
	if e != nil {
		var bad *tg.BotAPIError
		if errors.As(e, &bad) {
			description := strings.ToLower(bad.Description)
			if bad.ErrorCode == http.StatusForbidden || bad.ErrorCode == http.StatusBadRequest && (strings.Contains(description, "chat not found") || strings.Contains(description, "bot is not a member")) {
				return false, nil
			}
		}
		return false, channelindex.ErrUnavailable
	}
	admin, known := indexAdminStatus(m.Status)
	if !known || m.User.ID != bot || !m.User.Bot {
		return false, channelindex.ErrUnavailable
	}
	return admin, nil
}
