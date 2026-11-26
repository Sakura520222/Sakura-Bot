// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"context"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"strconv"
	"time"
)

// Recovery and scheduled jobs may outlive their original bindings. Guard the
// final Telegram operations as well as admission through the dispatcher.
type legacyGuardOps struct {
	guard.TelegramOps
	gate *legacyOwnership
}

func (g *legacyOwnership) guardOps(ops guard.TelegramOps) guard.TelegramOps {
	if g == nil {
		return ops
	}
	return legacyGuardOps{ops, g}
}
func (o legacyGuardOps) KnownGroupPeers() []mtproto.CachedPeer {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var allowed []mtproto.CachedPeer
	for _, p := range o.TelegramOps.KnownGroupPeers() {
		if o.gate.allow(ctx, p.MarkedID) {
			allowed = append(allowed, p)
		}
	}
	return allowed
}
func (o legacyGuardOps) ResolveChannel(ctx context.Context, ref string) (*mtproto.ChannelInfo, error) {
	id, ok := o.gate.resolve(ctx, ref)
	if !ok {
		return nil, errLegacyScope
	}
	return o.TelegramOps.ResolveChannel(ctx, strconv.FormatInt(id, 10))
}
func (o legacyGuardOps) Permissions(ctx context.Context, chat, user int64) (*mtproto.ParticipantPermissions, error) {
	if !o.gate.allow(ctx, chat) {
		return nil, errLegacyScope
	}
	return o.TelegramOps.Permissions(ctx, chat, user)
}
func (o legacyGuardOps) Rights(ctx context.Context, chat, user int64) (mtproto.BannedRights, error) {
	if !o.gate.allow(ctx, chat) {
		return mtproto.BannedRights{}, errLegacyScope
	}
	return o.TelegramOps.Rights(ctx, chat, user)
}
func (o legacyGuardOps) SetRights(ctx context.Context, chat, user int64, rights mtproto.BannedRights) error {
	if !o.gate.allow(ctx, chat) {
		return errLegacyScope
	}
	return o.TelegramOps.SetRights(ctx, chat, user, rights)
}
func (o legacyGuardOps) Ban(ctx context.Context, chat, user int64) error {
	if !o.gate.allow(ctx, chat) {
		return errLegacyScope
	}
	return o.TelegramOps.Ban(ctx, chat, user)
}
func (o legacyGuardOps) Unban(ctx context.Context, chat, user int64) error {
	if !o.gate.allow(ctx, chat) {
		return errLegacyScope
	}
	return o.TelegramOps.Unban(ctx, chat, user)
}
func (o legacyGuardOps) KickBasicGroup(ctx context.Context, chat, user int64) error {
	if !o.gate.allow(ctx, chat) {
		return errLegacyScope
	}
	return o.TelegramOps.KickBasicGroup(ctx, chat, user)
}
func (o legacyGuardOps) DeleteMessages(ctx context.Context, chat int64, ids []int) error {
	if !o.gate.allow(ctx, chat) {
		return errLegacyScope
	}
	return o.TelegramOps.DeleteMessages(ctx, chat, ids)
}
func (o legacyGuardOps) GetMessages(ctx context.Context, chat int64, ids []int) ([]*mtproto.IncomingMessage, error) {
	if !o.gate.allow(ctx, chat) {
		return nil, errLegacyScope
	}
	return o.TelegramOps.GetMessages(ctx, chat, ids)
}
func (o legacyGuardOps) SendMessage(ctx context.Context, target any, text string, opts mtproto.SendOptions) (int, error) {
	id, err := o.gate.target(ctx, target)
	if err != nil {
		return 0, err
	}
	return o.TelegramOps.SendMessage(ctx, id, text, opts)
}
func (o legacyGuardOps) SendOnce(ctx context.Context, chat int64, text string, opts mtproto.SendOptions, random int64) (int, error) {
	if !o.gate.allow(ctx, chat) {
		return 0, errLegacyScope
	}
	return o.TelegramOps.SendOnce(ctx, chat, text, opts, random)
}
func (o legacyGuardOps) EditMessage(ctx context.Context, target any, id int, text string, opts mtproto.SendOptions) error {
	peer, err := o.gate.target(ctx, target)
	if err != nil {
		return err
	}
	return o.TelegramOps.EditMessage(ctx, peer, id, text, opts)
}
func (o legacyGuardOps) ForwardOnce(ctx context.Context, target, src int64, id int, random int64) error {
	if !o.gate.allow(ctx, target) || !o.gate.allow(ctx, src) {
		return errLegacyScope
	}
	return o.TelegramOps.ForwardOnce(ctx, target, src, id, random)
}
func (o legacyGuardOps) JoinRequest(ctx context.Context, chat, user int64, yes bool) error {
	if !o.gate.allow(ctx, chat) {
		return errLegacyScope
	}
	return o.TelegramOps.JoinRequest(ctx, chat, user, yes)
}
func (o legacyGuardOps) LeaveChat(ctx context.Context, chat int64) error {
	if !o.gate.allow(ctx, chat) {
		return errLegacyScope
	}
	return o.TelegramOps.LeaveChat(ctx, chat)
}
func (o legacyGuardOps) ScanDeletedParticipants(ctx context.Context, chat int64, offset, limit int) (*mtproto.DeletedParticipantsPage, error) {
	if !o.gate.allow(ctx, chat) {
		return nil, errLegacyScope
	}
	return o.TelegramOps.ScanDeletedParticipants(ctx, chat, offset, limit)
}
func (o legacyGuardOps) ScanHistoryDeletedSenders(ctx context.Context, chat int64, offset, limit int) (*mtproto.DeletedHistoryPage, error) {
	if !o.gate.allow(ctx, chat) {
		return nil, errLegacyScope
	}
	return o.TelegramOps.ScanHistoryDeletedSenders(ctx, chat, offset, limit)
}
func (o legacyGuardOps) RevokeMessagesViaBotAPI(ctx context.Context, token string, chat, user int64) error {
	if !o.gate.allow(ctx, chat) {
		return errLegacyScope
	}
	return o.TelegramOps.RevokeMessagesViaBotAPI(ctx, token, chat, user)
}
