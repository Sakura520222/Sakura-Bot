// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

type channelKnowledgeEvents struct {
	webhookOriginal   bool
	legacy            *legacyOwnership
	distributeDeleted func(context.Context, tenant.ManagedChat, []int64) error
	resolve           func(context.Context, int64) (*tenant.ManagedChat, error)
	apply             func(context.Context, tenant.ManagedChat, int64, []knowledgearchive.Mutation) error
	saas              bool
	logger            *slog.Logger
}

// message returns whether the event can continue to the default tenant's
// legacy consumers. Only the main Bot supplies private archive content.
func (k channelKnowledgeEvents) message(ctx context.Context, msg *mtproto.IncomingMessage, mainBot, edited bool) bool {
	if msg.ChatID >= 0 {
		return true
	}
	if k.legacy != nil {
		k.legacy.observe(msg.ChatID, msg.ChatUsername)
		k.legacy.observeDiscussion(ctx, msg)
	}
	if msg.ChannelPTS <= 0 && !msg.IsBroadcast && !msg.IsSupergroup && !k.saas {
		return true
	}
	var changes []knowledgearchive.Mutation
	if mainBot && msg.ChannelPTS > 0 && msg.ID > 0 {
		text := msg.Text
		if strings.TrimSpace(text) == "" {
			text = ""
		}
		if text != "" || edited {
			changedAt := msg.Date.Unix()
			if msg.EditDate != nil {
				changedAt = msg.EditDate.Unix()
			}
			changes = []knowledgearchive.Mutation{{
				MessageID: int64(msg.ID), PublishedAt: msg.Date.Unix(), ChangedAt: changedAt, Text: text, ProtectionKnown: true, Protected: msg.ProtectedContent,
			}}
		}
	}
	return k.route(ctx, msg.ChatID, msg.ChannelPTS, changes)
}

func (k channelKnowledgeEvents) deleted(ctx context.Context, ev mtproto.DeletedMessagesEvent, mainBot bool) bool {
	if ev.ChannelID <= 0 {
		return !k.saas || ev.ChatID != 0 && k.legacy != nil && k.legacy.allow(ctx, ev.ChatID)
	}
	var changes []knowledgearchive.Mutation
	if (mainBot || k.webhookOriginal && k.legacy != nil && k.legacy.allow(ctx, ev.ChatID)) && ev.ChannelPTS > 0 {
		changes = make([]knowledgearchive.Mutation, 0, len(ev.MessageIDs))
		for _, id := range ev.MessageIDs {
			if id > 0 {
				changes = append(changes, knowledgearchive.Mutation{MessageID: int64(id), Deleted: true})
			}
		}
	}
	return k.route(ctx, ev.ChatID, ev.ChannelPTS, changes, !mainBot && k.webhookOriginal)
}

func (k channelKnowledgeEvents) route(ctx context.Context, telegramChatID int64, pts int, changes []knowledgearchive.Mutation, onlyOriginal ...bool) bool {
	chat, err := k.resolve(ctx, telegramChatID)
	if errors.Is(err, tenantstore.ErrNotFound) {
		return !k.saas || k.legacy != nil && k.legacy.unbound(ctx, telegramChatID)
	}
	if err != nil {
		k.logger.Warn("查询频道租户归属失败，已跳过该事件", "chat_id", telegramChatID, "error", err)
		return false
	}
	if len(onlyOriginal) > 0 && onlyOriginal[0] && chat.TenantID != tenant.DefaultTenantID {
		return false
	}
	if chat.Enabled && chat.ChatType == tenant.ChatTypeChannel && len(changes) > 0 {
		scopedCtx := tenant.WithContext(ctx, tenant.Context{
			TenantID: chat.TenantID, CommunityID: chat.CommunityID, ActorID: "main-bot",
		})
		if k.distributeDeleted != nil && changes[0].Deleted {
			ids := make([]int64, 0, len(changes))
			for _, change := range changes {
				if change.Deleted {
					ids = append(ids, change.MessageID)
				}
			}
			if err := k.distributeDeleted(scopedCtx, *chat, ids); err != nil && ctx.Err() == nil {
				k.logger.Warn("记录频道分发撤回失败", "asset_id", chat.ID, "error", err)
			}
		}
		if err := k.apply(scopedCtx, *chat, int64(pts), changes); err != nil &&
			!errors.Is(err, knowledgearchive.ErrArchiveChatUnavailable) && ctx.Err() == nil {
			k.logger.Warn("写入私有频道归档失败", "asset_id", chat.ID, "pts", pts, "error", err)
		}
	}
	return chat.Enabled && chat.TenantID == tenant.DefaultTenantID
}
