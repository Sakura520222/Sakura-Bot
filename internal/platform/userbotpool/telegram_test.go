// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"errors"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

func TestTelegramReadHonorsChannelAndMessageProtection(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		before, after, admin bool
		wantRPC, wantSaved   int
		deny                 bool
	}{
		{"protected at start", true, false, true, 0, 0, true},
		{"not a channel administrator", false, false, false, 0, 0, true},
		{"protected during read", false, true, true, 1, 0, true},
		{"message-level protection", false, false, true, 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks, reads := 0, 0
			api := tg.NewClient(telegram.InvokeFunc(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
				switch req := in.(type) {
				case *tg.ChannelsGetChannelsRequest:
					checks++
					ch := &tg.Channel{ID: 1234567890, Broadcast: true, Creator: tc.admin, Noforwards: tc.before || checks > 1 && tc.after}
					out.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{ch}}
				case *tg.MessagesGetHistoryRequest:
					reads++
					if req.Peer.(*tg.InputPeerChannel).ChannelID != 1234567890 {
						t.Fatal("unexpected channel")
					}
					peer := &tg.PeerChannel{ChannelID: 1234567890}
					out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{Messages: []tg.MessageClass{
						&tg.Message{ID: 42, PeerID: peer, Date: 100, Post: true, Noforwards: true, Message: "protected fixture"},
						&tg.Message{ID: 41, PeerID: peer, Date: 100, Post: true, Message: "authorized fixture"}}}
				default:
					t.Fatalf("unexpected RPC %T", in)
				}
				return nil
			}))
			p, e := readAuthorizedPage(t.Context(), api, tenant.ManagedChat{TelegramChatID: -1001234567890}, Peer{1234567890, 789}, Job{Since: 1, Max: 10})
			if errors.Is(e, ErrProtected) != tc.deny || reads != tc.wantRPC || len(p.Items) != tc.wantSaved {
				t.Fatalf("err=%v calls=%d saved=%d", e, reads, len(p.Items))
			}
			if tc.wantSaved == 1 && p.Items[0].Text != "authorized fixture" {
				t.Fatal("protected message entered page")
			}
		})
	}
}

func TestPrivatePeerResolutionOnlyChecksSelectedInvite(t *testing.T) {
	const raw int64 = 1234567890
	ch := &tg.Channel{ID: raw, Broadcast: true, Creator: true}
	ch.SetAccessHash(99)
	calls := 0
	api := tg.NewClient(telegram.InvokeFunc(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		calls++
		switch req := in.(type) {
		case *tg.MessagesCheckChatInviteRequest:
			if req.Hash != "test-invite" {
				t.Fatal("unexpected invite")
			}
			out.(*tg.ChatInviteBox).ChatInvite = &tg.ChatInviteAlready{Chat: ch}
		case *tg.ChannelsGetChannelsRequest:
			out.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{ch}}
		default:
			t.Fatalf("unexpected RPC %T", in)
		}
		return nil
	}))
	chat := tenant.ManagedChat{TelegramChatID: -1001234567890}
	if _, e := verifiedChannel(t.Context(), api, chat, Peer{}, ""); !errors.Is(e, ErrProtected) || calls != 0 {
		t.Fatalf("private channel without explicit reference %v calls=%d", e, calls)
	}
	p, e := verifiedChannel(t.Context(), api, chat, Peer{}, "test-invite")
	if e != nil || p.ID != raw || p.Hash != 99 || calls != 2 {
		t.Fatalf("peer %+v calls %d err %v", p, calls, e)
	}
	invalid := []string{"https://other.test/+abc", "https://t.me/+abc?token=ignored", "https://t.me/joinchat/../x", "tg://proxy?server=anything"}
	for _, link := range invalid {
		if _, e := privateInvite(link); !errors.Is(e, ErrInput) {
			t.Fatalf("unrecognized link accepted")
		}
	}
}
