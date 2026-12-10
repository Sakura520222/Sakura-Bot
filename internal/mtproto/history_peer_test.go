// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestPublicHistoryPeerRequiresCanonicalBroadcast(t *testing.T) {
	const channelID = 42
	other := &tg.Channel{ID: 45, Broadcast: true}
	other.SetAccessHash(123)
	for _, tc := range []struct {
		name   string
		peerID int64
		change func(*tg.Channel)
		valid  bool
	}{
		{name: "exact broadcast", peerID: channelID, valid: true},
		{name: "username moved", peerID: other.ID},
		{name: "wrong entity", peerID: channelID, change: func(ch *tg.Channel) { ch.ID = other.ID }},
		{name: "protected", peerID: channelID, change: func(ch *tg.Channel) { ch.Noforwards = true }},
		{name: "restricted", peerID: channelID, change: func(ch *tg.Channel) { ch.Restricted = true }},
		{name: "supergroup", peerID: channelID, change: func(ch *tg.Channel) { ch.Megagroup = true }},
		{name: "incomplete", peerID: channelID, change: func(ch *tg.Channel) { ch.Min = true }},
		{name: "zero access hash", peerID: channelID, change: func(ch *tg.Channel) { ch.SetAccessHash(0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			channel := &tg.Channel{ID: channelID, Broadcast: true}
			channel.SetAccessHash(456)
			if tc.change != nil {
				tc.change(channel)
			}
			resolved := &tg.ContactsResolvedPeer{Peer: &tg.PeerChannel{ChannelID: tc.peerID}, Chats: []tg.ChatClass{other, channel}}
			got := exactPublicHistoryChannel(resolved, channelID)
			if (got != nil) != tc.valid || got != nil && got != channel {
				t.Fatalf("unexpected resolved history channel: %+v", got)
			}
		})
	}
}

func TestPrivateHistoryPeerRecoversOnlyExactColdChannelError(t *testing.T) {
	const botID, rawID, freshHash, warmHash = 12, 42, 234, 789
	channel := ChannelMarkedID(rawID)
	transport := errors.New("fixture disconnected transport")
	for _, tt := range []struct {
		name           string
		first          error
		wantRPC        string
		seed           bool
		change         func(*tg.Channel)
		identityChange bool
		wantHashes     []int64
		wantProbe      bool
		wantError      error
	}{
		{name: "zero hash already works", wantHashes: []int64{0}},
		{name: "recover cold channel", first: tgerr.New(400, "CHANNEL_INVALID"), wantHashes: []int64{0, freshHash}, wantProbe: true},
		{name: "warm hash rejected", seed: true, first: tgerr.New(400, "CHANNEL_INVALID"), wantHashes: []int64{warmHash}, wantRPC: "CHANNEL_INVALID"},
		{name: "channel access denied", first: tgerr.New(406, "CHANNEL_PRIVATE"), wantHashes: []int64{0}, wantRPC: "CHANNEL_PRIVATE"},
		{name: "flood wait", first: tgerr.New(420, "FLOOD_WAIT_10"), wantHashes: []int64{0}, wantRPC: "FLOOD_WAIT"},
		{name: "network failure", first: transport, wantHashes: []int64{0}, wantError: transport},
		{name: "wrong channel", first: tgerr.New(400, "CHANNEL_INVALID"), wantHashes: []int64{0}, wantProbe: true, wantError: ErrPrivateHistoryPeer,
			change: func(ch *tg.Channel) { ch.ID++ }},
		{name: "protected channel", first: tgerr.New(400, "CHANNEL_INVALID"), wantHashes: []int64{0}, wantProbe: true, wantError: ErrPrivateHistoryPeer,
			change: func(ch *tg.Channel) { ch.Noforwards = true }},
		{name: "min channel", first: tgerr.New(400, "CHANNEL_INVALID"), wantHashes: []int64{0}, wantProbe: true, wantError: ErrPrivateHistoryPeer,
			change: func(ch *tg.Channel) { ch.Min = true }},
		{name: "Bot no longer a member", first: tgerr.New(400, "CHANNEL_INVALID"), wantHashes: []int64{0}, wantProbe: true, wantError: ErrPrivateHistoryPeer,
			change: func(ch *tg.Channel) { ch.Left = true }},
		{name: "authentication changed", first: tgerr.New(400, "CHANNEL_INVALID"), wantHashes: []int64{0}, wantProbe: true, wantError: ErrPrivateHistoryPeer, identityChange: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var hashes []int64
			var probes int
			var client *Client
			client = NewClientFromInvoker(mockInvokerFunc(func(_ context.Context, in bin.Encoder, output bin.Decoder) error {
				switch request := in.(type) {
				case *tg.ChannelsGetMessagesRequest:
					peer, ok := request.Channel.(*tg.InputChannel)
					if !ok || peer.ChannelID != rawID || len(request.ID) != 1 || request.ID[0].(*tg.InputMessageID).ID != 77 {
						t.Fatalf("history requested another channel or message: %+v", request)
					}
					hashes = append(hashes, peer.AccessHash)
					if len(hashes) == 1 && tt.first != nil {
						return tt.first
					}
					output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{
						Messages: []tg.MessageClass{&tg.Message{ID: 77, Date: 100, PeerID: &tg.PeerChannel{ChannelID: rawID}, Message: "synthetic private history"}},
					}
				case *tg.ChannelsGetChannelsRequest:
					probes++
					if len(request.ID) != 1 {
						t.Fatal("peer lookup must contain a single channel")
					}
					peer, ok := request.ID[0].(*tg.InputChannel)
					if !ok || peer.ChannelID != rawID || peer.AccessHash != 0 || client.SelfID() != botID {
						t.Fatalf("lookup used another channel, hash or login: %+v", peer)
					}
					verified := &tg.Channel{ID: rawID, Broadcast: true}
					verified.SetAccessHash(freshHash)
					if tt.change != nil {
						tt.change(verified)
					}
					if tt.identityChange {
						client.SetSelf(botID+1, "different")
					}
					output.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{verified}}
				default:
					t.Fatalf("unexpected RPC %T", in)
				}
				return nil
			}), WithSelf(botID, "fixture"))
			if tt.seed {
				if err := client.Peers().Put(CachedPeer{Kind: PeerKindChannel, RawID: rawID, MarkedID: channel, AccessHash: warmHash, HasAccessHash: true}); err != nil {
					t.Fatal(err)
				}
			}
			messages, err := client.GetPrivateHistoryMessages(t.Context(), botID, channel, []int{77})
			if !slices.Equal(hashes, tt.wantHashes) || probes > 1 || (probes == 1) != tt.wantProbe {
				t.Fatalf("unexpected RPC sequence: hashes=%v, probes=%d", hashes, probes)
			}
			switch {
			case tt.wantError != nil && !errors.Is(err, tt.wantError):
				t.Fatalf("expected %v, got %v", tt.wantError, err)
			case tt.wantRPC != "" && !tgerr.Is(err, tt.wantRPC):
				t.Fatalf("expected %s, got %v", tt.wantRPC, err)
			case tt.wantError == nil && tt.wantRPC == "":
				if err != nil || len(messages) != 1 || messages[0].ChatID != channel || messages[0].ID != 77 {
					t.Fatalf("exact history unavailable: %+v %v", messages, err)
				}
			}
			cached, found := client.Peers().GetByMarkedID(channel)
			if tt.wantProbe && err == nil && (!found || cached.AccessHash != freshHash) ||
				tt.wantProbe && err != nil && found || tt.seed && cached.AccessHash != warmHash {
				t.Fatalf("unexpected cache update: %+v", cached)
			}
		})
	}
}
