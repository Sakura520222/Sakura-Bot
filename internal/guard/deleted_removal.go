package guard

import (
	"context"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/gotd/td/tgerr"
)

// removeScannedDeleted is called after a durable dispatch claim. No action is
// replayed when the worker loses a receipt. A short-lived restriction bounds
// the supergroup kick even if the process stops before releasing it.
func removeScannedDeleted(ctx context.Context, ops TelegramOps, chat, user int64) (string, string) {
	p, e := ops.Permissions(ctx, chat, user)
	if tgerr.Is(e, "USER_NOT_PARTICIPANT") {
		return "skipped", "该账号已不在群中"
	}
	if e != nil || p == nil || p.UserID != user {
		return "review", "无法确认目标账号当前的群成员状态"
	}
	if !p.IsMember || p.IsBanned || p.IsAdmin || p.IsCreator || p.BannedRights.HasAnyRestriction() {
		return "skipped", "目标不是可移除的普通群成员，已保留当前权限"
	}
	if isBasicGroupID(chat) {
		if e = ops.KickBasicGroup(ctx, chat, user); e != nil {
			return "review", "普通群移除回执未确认，请核查群成员状态"
		}
	} else {
		until := time.Now().Add(10 * time.Minute).Unix()
		if e = ops.SetRights(ctx, chat, user, mtproto.BannedRights{ViewMessages: true, UntilDate: until}); e != nil {
			return "review", "临时移除回执未确认，请核查目标账号的限制状态"
		}
		current, e := ops.Permissions(ctx, chat, user)
		if e != nil || current == nil || current.UserID != user || !current.IsBanned || current.KickedBy != ops.BotID() || current.BannedRights.UntilDate != until {
			return "review", "无法确认当前限制属于本次移除，请核查限制来源"
		}
		if e = ops.Unban(ctx, chat, user); e != nil {
			return "review", "解除本次临时限制的回执未确认，请核查限制状态"
		}
	}
	p, e = ops.Permissions(ctx, chat, user)
	if tgerr.Is(e, "USER_NOT_PARTICIPANT") || e == nil && p != nil && p.UserID == user && !p.IsMember && !p.IsBanned {
		return "removed", "已确认账号离群"
	}
	return "review", "最终成员或封禁状态未确认，请核查 Telegram 记录"
}
