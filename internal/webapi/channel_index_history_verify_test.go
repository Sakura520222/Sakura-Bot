// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func verifiedChannelHistoryScope(t *testing.T) (context.Context, tenant.ManagedChat, channelindex.Enrollment) {
	t.Helper()
	chat := tenant.ManagedChat{
		TenantID: "tenant-a", CommunityID: "community-a", ID: "channel-a",
		TelegramChatID: -1000000000012, ChatType: tenant.ChatTypeChannel, Enabled: true,
	}
	v := channelindex.Enrollment{
		TenantID: chat.TenantID, CommunityID: chat.CommunityID, ManagedChatID: chat.ID, TelegramChatID: chat.TelegramChatID,
		CreatorUserID: "site-owner", CreatorTelegramID: 73, MainBotID: 42, Enabled: true,
		StartedAt: 1_750_000_000_000, Revision: 9,
	}
	ctx := tenant.WithContext(t.Context(), tenant.Context{
		TenantID: chat.TenantID, CommunityID: chat.CommunityID, ActorID: v.CreatorUserID,
	})
	return ctx, chat, v
}

func TestVerifiedChannelIndexHistoryUsesCanonicalBotMessages(t *testing.T) {
	ctx, chat, v := verifiedChannelHistoryScope(t)
	date := time.Unix(1_750_000_123, 0)
	edited := date.Add(time.Minute)
	const exactText = "verified post\nKeep Telegram's exact spacing. "
	var steps []string
	enrollment, got, err := verifyChannelIndexHistoryPage(ctx, chat, v.MainBotID, v.CreatorTelegramID, []int64{7, 8, 9, 10},
		func(context.Context) (channelindex.Enrollment, error) {
			steps = append(steps, "admit")
			return v, nil
		},
		func(_ context.Context, channel int64, ids []int) ([]*mtproto.IncomingMessage, error) {
			steps = append(steps, "read")
			if channel != chat.TelegramChatID || !slices.Equal(ids, []int{7, 8, 9, 10}) {
				t.Fatalf("unexpected Bot fetch: channel=%d ids=%v", channel, ids)
			}
			return []*mtproto.IncomingMessage{
				{ID: 10, ChatID: channel, IsBroadcast: true, Date: date, Text: "second post"},
				{ID: 9, ChatID: channel, IsBroadcast: true, Date: date, Text: "protected fixture", ProtectedContent: true},
				{ID: 7, ChatID: channel, IsBroadcast: true, Date: date, EditDate: &edited, Text: exactText},
				// Telegram omits the deleted candidate 8 from the returned page.
			}, nil
		},
	)
	want := []knowledgearchive.Mutation{
		{MessageID: 7, PublishedAt: date.Unix(), ChangedAt: edited.Unix(), Text: exactText, ProtectionKnown: true},
		{MessageID: 10, PublishedAt: date.Unix(), ChangedAt: date.Unix(), Text: "second post", ProtectionKnown: true},
	}
	if err != nil || enrollment.Revision != v.Revision || enrollment.StartedAt != v.StartedAt ||
		!slices.Equal(got, want) || !slices.Equal(steps, []string{"admit", "read", "admit"}) {
		t.Fatalf("history verification: enrollment=%+v messages=%+v steps=%v err=%v", enrollment, got, steps, err)
	}
}

func TestVerifiedChannelIndexHistoryRejectsChangedAuthorityAndInvalidMessages(t *testing.T) {
	for _, test := range []struct {
		name      string
		device    int64
		candidate []int64
		change    func(*mtproto.IncomingMessage)
		replace   bool
		want      error
		admitted  int
	}{
		{name: "invalid candidate ID", device: 73, candidate: []int64{1 << 31}, want: channelindex.ErrInvalid},
		{name: "duplicate candidate", device: 73, candidate: []int64{7, 7}, want: channelindex.ErrInvalid},
		{name: "another device owner", device: 74, candidate: []int64{7}, want: channelindex.ErrForbidden, admitted: 1},
		{name: "another channel", device: 73, candidate: []int64{7}, change: func(m *mtproto.IncomingMessage) { m.ChatID-- }, want: channelindex.ErrTelegram, admitted: 1},
		{name: "unexpected message", device: 73, candidate: []int64{7}, change: func(m *mtproto.IncomingMessage) { m.ID++ }, want: channelindex.ErrTelegram, admitted: 1},
		{name: "not a broadcast post", device: 73, candidate: []int64{7}, change: func(m *mtproto.IncomingMessage) { m.IsBroadcast = false }, want: channelindex.ErrTelegram, admitted: 1},
		{name: "invalid edit date", device: 73, candidate: []int64{7}, change: func(m *mtproto.IncomingMessage) { earlier := m.Date.Add(-time.Second); m.EditDate = &earlier }, want: channelindex.ErrTelegram, admitted: 1},
		{name: "enrollment rotated during fetch", device: 73, candidate: []int64{7}, replace: true, want: channelindex.ErrConflict, admitted: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, chat, v := verifiedChannelHistoryScope(t)
			admitted := 0
			var read bool
			enrollment, got, err := verifyChannelIndexHistoryPage(ctx, chat, v.MainBotID, test.device, test.candidate,
				func(context.Context) (channelindex.Enrollment, error) {
					admitted++
					if test.replace && admitted == 2 {
						v.Revision++
					}
					return v, nil
				},
				func(context.Context, int64, []int) ([]*mtproto.IncomingMessage, error) {
					read = true
					msg := &mtproto.IncomingMessage{ID: 7, ChatID: chat.TelegramChatID, IsBroadcast: true, Date: time.Unix(1_750_000_123, 0), Text: "fixture"}
					if test.change != nil {
						test.change(msg)
					}
					return []*mtproto.IncomingMessage{msg}, nil
				},
			)
			if !errors.Is(err, test.want) || len(got) != 0 || enrollment.Revision != 0 || admitted != test.admitted {
				t.Fatalf("verification did not fail closed: messages=%v enrollment=%+v admissions=%d error=%v", got, enrollment, admitted, err)
			}
			if read && (errors.Is(err, channelindex.ErrInvalid) || errors.Is(err, channelindex.ErrForbidden)) {
				t.Fatal("untrusted input reached the Bot reader")
			}
		})
	}
}
