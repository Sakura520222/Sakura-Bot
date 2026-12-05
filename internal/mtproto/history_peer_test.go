// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"testing"

	"github.com/gotd/td/tg"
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
