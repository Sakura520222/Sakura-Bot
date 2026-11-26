// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

var errLegacyScope = errors.New("Telegram chat is outside the default tenant")

type legacyOrigin struct{}

func (g *legacyOwnership) source(ctx context.Context, id int64) context.Context {
	if g == nil {
		return ctx
	}
	return context.WithValue(ctx, legacyOrigin{}, id)
}
func (g *legacyOwnership) permitsOrigin(ctx context.Context) bool {
	if g == nil {
		return true
	}
	id, ok := ctx.Value(legacyOrigin{}).(int64)
	return !ok || g.allow(ctx, id)
}
func (g *legacyOwnership) summaryScope(ctx context.Context, ref string) (context.Context, bool) {
	if g == nil {
		return ctx, true
	}
	id, ok := g.resolve(ctx, ref)
	if !ok {
		return ctx, false
	}
	return g.source(ctx, id), true
}

type legacyMessenger struct {
	mtproto.Messenger
	gate *legacyOwnership
}

func (g *legacyOwnership) wrap(client mtproto.Messenger) mtproto.Messenger {
	if g == nil || client == nil {
		return client
	}
	return legacyMessenger{Messenger: client, gate: g}
}
func (g *legacyOwnership) target(ctx context.Context, input any) (any, error) {
	if g == nil {
		return input, nil
	}
	if !g.permitsOrigin(ctx) {
		return nil, errLegacyScope
	}
	var id int64
	switch v := input.(type) {
	case int64:
		id = v
	case int:
		id = int64(v)
	case string:
		resolved, ok := g.resolve(ctx, v)
		if !ok {
			return nil, errLegacyScope
		}
		return resolved, nil
	case *mtproto.ChannelInfo:
		if v != nil {
			id = v.MarkedID
		}
	default:
		return nil, errLegacyScope
	}
	if id == 0 || !g.allow(ctx, id) {
		return nil, errLegacyScope
	}
	return id, nil
}
func (m legacyMessenger) channelRef(ctx context.Context, ref string) (string, error) {
	if !m.gate.permitsOrigin(ctx) {
		return "", errLegacyScope
	}
	id, ok := m.gate.resolve(ctx, ref)
	if !ok {
		return "", errLegacyScope
	}
	return strconv.FormatInt(id, 10), nil
}
func (m legacyMessenger) ResolveChannel(ctx context.Context, ref string) (*mtproto.ChannelInfo, error) {
	c, err := m.channelRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	return m.Messenger.ResolveChannel(ctx, c)
}
func (m legacyMessenger) GetLinkedDiscussionChatID(ctx context.Context, ref string) (int64, error) {
	src, ok := m.gate.resolve(ctx, ref)
	if !ok {
		return 0, errLegacyScope
	}
	linked, err := m.Messenger.GetLinkedDiscussionChatID(ctx, strconv.FormatInt(src, 10))
	if err != nil || linked == 0 {
		return linked, err
	}
	m.gate.link(ctx, src, linked)
	if !m.gate.allow(ctx, linked) {
		return 0, errLegacyScope
	}
	return linked, nil
}
func (m legacyMessenger) SendMessage(ctx context.Context, target any, text string, o mtproto.SendOptions) (int, error) {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return 0, err
	}
	return m.Messenger.SendMessage(ctx, t, text, o)
}
func (m legacyMessenger) SendLongMessage(ctx context.Context, target any, text string, o mtproto.SendOptions) ([]int, error) {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return nil, err
	}
	return m.Messenger.SendLongMessage(ctx, t, text, o)
}
func (m legacyMessenger) EditMessage(ctx context.Context, target any, id int, text string, o mtproto.SendOptions) error {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return err
	}
	return m.Messenger.EditMessage(ctx, t, id, text, o)
}
func (m legacyMessenger) DeleteMessages(ctx context.Context, target any, ids []int) error {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return err
	}
	return m.Messenger.DeleteMessages(ctx, t, ids)
}
func (m legacyMessenger) ForwardMessages(ctx context.Context, from, to any, ids []int) ([]int, error) {
	src, err := m.gate.target(ctx, from)
	if err != nil {
		return nil, err
	}
	dst, err := m.gate.target(ctx, to)
	if err != nil {
		return nil, err
	}
	return m.Messenger.ForwardMessages(ctx, src, dst, ids)
}
func (m legacyMessenger) PinMessage(ctx context.Context, target any, id int, silent bool) error {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return err
	}
	return m.Messenger.PinMessage(ctx, t, id, silent)
}
func (m legacyMessenger) SendPoll(ctx context.Context, target any, o mtproto.PollSendOptions) (int, error) {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return 0, err
	}
	return m.Messenger.SendPoll(ctx, t, o)
}
func (m legacyMessenger) SendMedia(ctx context.Context, target any, item mtproto.MediaUpload, o mtproto.SendOptions) (int, error) {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return 0, err
	}
	return m.Messenger.SendMedia(ctx, t, item, o)
}
func (m legacyMessenger) SendAlbum(ctx context.Context, target any, items []mtproto.MediaUpload, o mtproto.SendOptions) ([]int, error) {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return nil, err
	}
	return m.Messenger.SendAlbum(ctx, t, items, o)
}
func (m legacyMessenger) GetMessages(ctx context.Context, target any, ids []int) ([]*mtproto.IncomingMessage, error) {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return nil, err
	}
	return m.Messenger.GetMessages(ctx, t, ids)
}
func (m legacyMessenger) FetchChannelHistory(ctx context.Context, ref string, start time.Time, exclude map[int]bool) ([]*mtproto.IncomingMessage, *mtproto.ChannelInfo, error) {
	c, err := m.channelRef(ctx, ref)
	if err != nil {
		return nil, nil, err
	}
	out, info, err := m.Messenger.FetchChannelHistory(ctx, c, start, exclude)
	if err == nil && (info == nil || !m.gate.allow(ctx, info.MarkedID)) {
		return nil, nil, errLegacyScope
	}
	return out, info, err
}
func (m legacyMessenger) DownloadProfilePhoto(ctx context.Context, target any, limit int64) ([]byte, int64, error) {
	t, err := m.gate.target(ctx, target)
	if err != nil {
		return nil, 0, err
	}
	return m.Messenger.DownloadProfilePhoto(ctx, t, limit)
}

// Preserve the Wiki collector's bounded, ascending scan when decorating the
// concrete MTProto client. Recheck ownership before exposing each page.
func (m legacyMessenger) WalkChannelHistoryAfter(ctx context.Context, ref string, start time.Time, after int, visit func(*mtproto.IncomingMessage) error) error {
	c, err := m.channelRef(ctx, ref)
	if err != nil {
		return err
	}
	id, _ := strconv.ParseInt(c, 10, 64)
	checked := func(msg *mtproto.IncomingMessage) error {
		if !m.gate.allow(ctx, id) {
			return errLegacyScope
		}
		return visit(msg)
	}
	if walk, ok := m.Messenger.(interface {
		WalkChannelHistoryAfter(context.Context, string, time.Time, int, func(*mtproto.IncomingMessage) error) error
	}); ok {
		return walk.WalkChannelHistoryAfter(ctx, c, start, after, checked)
	}
	msgs, _, err := m.FetchChannelHistory(ctx, c, start, nil)
	if err != nil {
		return err
	}
	for _, msg := range msgs {
		if msg != nil && msg.ID > after {
			if err := checked(msg); err != nil {
				return err
			}
		}
	}
	return nil
}
