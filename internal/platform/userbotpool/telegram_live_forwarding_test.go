// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

func TestLiveOperationsReuseTheVerifiedClient(t *testing.T) {
	ctx := t.Context()
	native := &telegram.Client{}
	var storage session.StorageMemory
	data := []byte("synthetic session")
	if err := storage.StoreSession(ctx, data); err != nil {
		t.Fatal(err)
	}
	transport := Telegram{live: &telegramLiveSession{client: native, storage: &storage, expected: 19}}
	guards := 0
	access := Access{Expected: 19, Guard: func(context.Context) error {
		guards++
		return nil
	}}
	next, err := transport.runClient(ctx, access, func(call context.Context, active *telegram.Client) error {
		if active != native {
			t.Fatal("operation opened another MTProto client")
		}
		guard, ok := call.Value(telegramOperationGuard{}).(func(context.Context) error)
		if !ok {
			t.Fatal("operation lost its own lease guard")
		}
		return guard(call)
	})
	if err != nil || !bytes.Equal(next, data) || guards != 2 {
		t.Fatalf("reused session or guard unexpectedly changed: %v, checks=%d", err, guards)
	}
	access.Expected = 24
	if _, err := transport.runClient(ctx, access, func(context.Context, *telegram.Client) error {
		t.Fatal("another account used the active client")
		return nil
	}); !errors.Is(err, ErrMismatch) {
		t.Fatalf("foreign session returned %v", err)
	}
}

func TestChannelSocketHints(t *testing.T) {
	const raw, second int64 = 1234567991, 1234567992
	chat, other := mtproto.ChannelMarkedID(raw), mtproto.ChannelMarkedID(second)
	msg := &tg.Message{ID: 17, PeerID: &tg.PeerChannel{ChannelID: raw}, Message: "not passed to scheduler"}
	absent := &tg.UpdateChannelTooLong{ChannelID: second}
	batch := &tg.UpdatesCombined{Updates: []tg.UpdateClass{
		&tg.UpdateEditChannelMessage{Pts: 23, Message: msg},
		&tg.UpdateNewChannelMessage{Pts: 21, Message: msg},
		&tg.UpdateDeleteChannelMessages{Pts: 27, ChannelID: raw, Messages: []int{17}},
		&tg.UpdateNewMessage{Pts: 40, Message: &tg.Message{PeerID: &tg.PeerUser{UserID: 41}}},
		absent,
	}}
	if got := channelUpdateHints(batch); !maps.Equal(got, map[int64]int64{chat: 27, other: 0}) {
		t.Fatalf("channel push hints = %v", got)
	}
	absent.SetPts(80)
	if got := channelUpdateHints(&tg.UpdateShort{Update: absent}); !maps.Equal(got, map[int64]int64{other: 80}) {
		t.Fatalf("short channel gap hint = %v", got)
	}
	if got := channelUpdateHints(&tg.UpdatesTooLong{}); !maps.Equal(got, map[int64]int64{0: 0}) {
		t.Fatalf("global gap hint = %v", got)
	}
	if got := channelUpdateHints(&tg.UpdateShortMessage{ID: 1, UserID: 2, Pts: 40}); len(got) != 0 {
		t.Fatalf("private update leaked into channel scheduling: %v", got)
	}
}

func TestLiveHintsCoalesceOnlyAuthorizedSources(t *testing.T) {
	one, two, foreign := mtproto.ChannelMarkedID(1234567991), mtproto.ChannelMarkedID(1234567992), mtproto.ChannelMarkedID(1234567993)
	h := newLiveHints([]liveSource{{chat: one, rule: "one"}, {chat: two, rule: "two"}})
	h.add(map[int64]int64{one: 80, foreign: 200})
	h.add(map[int64]int64{one: 33, two: 91})
	h.add(map[int64]int64{one: 85})
	if got := h.take(); !maps.Equal(got, map[int64]int64{one: 85, two: 91}) {
		t.Fatalf("scoped hint drain = %v", got)
	}
	select {
	case <-h.ready:
	default:
		t.Fatal("hint did not wake the worker")
	}
	h.add(map[int64]int64{foreign: 201})
	select {
	case <-h.ready:
		t.Fatal("an unrelated channel woke the worker")
	default:
	}
	h.add(map[int64]int64{one: 90})
	h.add(map[int64]int64{0: 0})
	h.add(map[int64]int64{two: 99})
	if got := h.take(); !maps.Equal(got, map[int64]int64{one: 0, two: 0}) {
		t.Fatalf("socket reset must catch up all owned sources: %v", got)
	}
}
