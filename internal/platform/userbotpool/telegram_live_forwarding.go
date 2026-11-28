// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"sync/atomic"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

type telegramLiveSession struct {
	client    *telegram.Client
	session   *sessionCheckpoint
	expected  int64
	shortPoll map[string]bool
}

type telegramOperationGuard struct{}

func (t Telegram) RunForwardingUpdates(ctx context.Context, access Access, shortPoll []string, wake func(map[int64]int64), run func(context.Context, Transport) error) ([]byte, error) {
	storage, err := newSessionCheckpoint(ctx, access)
	if err != nil {
		return nil, err
	}
	var verified, ready atomic.Bool
	handler := telegram.UpdateHandlerFunc(func(_ context.Context, updates tg.UpdatesClass) error {
		if verified.Load() {
			if hints := channelUpdateHints(updates); len(hints) > 0 {
				wake(hints)
			}
		}
		return nil
	})
	client := t.client(&storage.memory, handler, func(c context.Context) error {
		if guard, ok := c.Value(telegramOperationGuard{}).(func(context.Context) error); ok {
			return guard(c)
		}
		return access.Guard(c)
	}, func(state telegram.ConnectionState) {
		ready.Store(state == telegram.ConnectionStateReady)
	})
	t.live = &telegramLiveSession{client: client, session: storage, expected: access.Expected, shortPoll: make(map[string]bool, len(shortPoll))}
	for _, rule := range shortPoll {
		t.live.shortPoll[rule] = true
	}
	err = client.Run(ctx, func(c context.Context) error {
		if err := storage.verify(c, client, access.Expected, true); err != nil {
			return err
		}
		// Request the socket's update state. Channel positions remain in the
		// application's per-rule checkpoints.
		if _, err := client.API().UpdatesGetState(c); err != nil {
			return err
		}
		if err := t.checkpointLiveSession(c); err != nil {
			return err
		}
		verified.Store(true)
		defer verified.Store(false)
		stop := access.observeConnection(c, ready.Load)
		defer stop()
		if err := run(c, t); err != nil {
			return err
		}
		return t.checkpointLiveSession(c)
	})
	if err != nil {
		return nil, classify(err)
	}
	return storage.bytes()
}

func (t Telegram) checkpointLiveSession(ctx context.Context) error {
	if t.live == nil {
		return nil
	}
	return t.live.session.verify(ctx, t.live.client, t.live.expected, false)
}

// channelUpdateHints extracts ordering metadata only. Out-of-order or missing
// message bodies are read later through the authoritative channel difference.
func channelUpdateHints(updates tg.UpdatesClass) map[int64]int64 {
	var list []tg.UpdateClass
	switch v := updates.(type) {
	case *tg.Updates:
		list = v.Updates
	case *tg.UpdatesCombined:
		list = v.Updates
	case *tg.UpdateShort:
		list = []tg.UpdateClass{v.Update}
	case *tg.UpdatesTooLong:
		return map[int64]int64{0: 0}
	default:
		return nil
	}
	var hints map[int64]int64
	for _, update := range list {
		var chat, pts int64
		switch v := update.(type) {
		case *tg.UpdateNewChannelMessage:
			chat, pts = channelOfMessage(v.Message), int64(v.Pts)
		case *tg.UpdateEditChannelMessage:
			chat, pts = channelOfMessage(v.Message), int64(v.Pts)
		case *tg.UpdateDeleteChannelMessages:
			chat, pts = mtproto.ChannelMarkedID(v.ChannelID), int64(v.Pts)
		case *tg.UpdateChannelTooLong:
			latest, _ := v.GetPts()
			chat, pts = mtproto.ChannelMarkedID(v.ChannelID), int64(latest)
		case *tg.UpdateChannel:
			chat = mtproto.ChannelMarkedID(v.ChannelID)
		}
		if chat >= 0 || pts < 0 {
			continue
		}
		if hints == nil {
			hints = make(map[int64]int64)
		}
		previous, exists := hints[chat]
		if !exists || (previous != 0 && (pts == 0 || pts > previous)) {
			hints[chat] = pts
		}
	}
	return hints
}

func channelOfMessage(message tg.MessageClass) int64 {
	var peer tg.PeerClass
	switch v := message.(type) {
	case *tg.Message:
		peer = v.PeerID
	case *tg.MessageService:
		peer = v.PeerID
	}
	if channel, ok := peer.(*tg.PeerChannel); ok && channel.ChannelID > 0 {
		return mtproto.ChannelMarkedID(channel.ChannelID)
	}
	return 0
}
