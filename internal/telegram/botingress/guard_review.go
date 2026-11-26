// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (r *Runtime) reviewInChat(ctx, parent context.Context, e entry) error {
	group, err := r.repo.ResolveChatOwner(ctx, e.body.ChatID)
	if errors.Is(err, tenantstore.ErrNotFound) || err == nil && (!group.Enabled || group.ID != e.body.Asset || group.TenantID != e.tenant || group.CommunityID != e.body.Community) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	var policy tenant.AdminSyncPolicy
	var locale string
	err = r.db.Raw().QueryRowContext(ctx, `SELECT telegram_admin_sync_policy,locale FROM communities WHERE tenant_id=? AND id=?`, e.tenant, group.CommunityID).Scan(&policy, &locale)
	if err != nil {
		return r.retry(parent, e)
	}
	status, err := r.liveMember(ctx, group.TelegramChatID, e.body.User)
	if denied(err) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	if !status.IsAdmin() || group.ChatType == tenant.ChatTypeSupergroup && status.Status != "creator" && !status.CanDeleteMessages {
		return r.finish(parent, e, "rejected")
	}
	if group.ChatType == tenant.ChatTypeGroup {
		status.CanDeleteMessages = true
	}
	linked, err := r.liveAdmin(ctx, e.tenant, group.CommunityID, group.TelegramChatID, e.body.User, policy, status, rbac.PermGuardModerate)
	if err != nil {
		if denied(err) {
			return r.finish(parent, e, "rejected")
		}
		return r.retry(parent, e)
	}
	actor := "tg:" + formatID(e.body.User)
	if linked != nil {
		actor = linked.UserID
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: e.tenant, CommunityID: group.CommunityID, ActorID: actor})
	if err = r.guard.ReviewMessage(ctx, *group, e.body.MessageID); err != nil {
		if errors.Is(err, managedguard.ErrAsset) || errors.Is(err, managedguard.ErrConflict) {
			return r.finish(parent, e, "rejected")
		}
		return r.retry(parent, e)
	}
	return r.sendInteractiveReply(ctx, e, group.TelegramChatID, tg.DirectSendMessageParams{ChatID: group.TelegramChatID, MessageThreadID: e.body.Topic, Text: i18n.TLang(locale, "assistant.guard_reviewed", nil)})
}
