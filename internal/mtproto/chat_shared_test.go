// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"context"
	"testing"

	"github.com/gotd/td/tg"
)

func TestDispatcherChatShared(t *testing.T) {
	const (
		botID      = 12345
		operatorID = 54321
		channelID  = 1234567890
		ordinaryID = 45678
	)
	dispatcher := NewDispatcher(nil, nil)
	dispatcher.SetSelfID(botID)
	var received []ChatSharedEvent
	dispatcher.OnChatShared(func(_ context.Context, event ChatSharedEvent) { received = append(received, event) })

	operator := &tg.PeerUser{UserID: operatorID}
	channel := &tg.MessageActionRequestedPeerSentMe{
		ButtonID: -42, Peers: []tg.RequestedPeerClass{&tg.RequestedPeerChannel{ChannelID: channelID}},
	}
	group := &tg.MessageActionRequestedPeer{ButtonID: 42, Peers: []tg.PeerClass{&tg.PeerChat{ChatID: ordinaryID}}}
	for _, msg := range []*tg.MessageService{
		{PeerID: operator, Action: channel},
		{PeerID: operator, FromID: operator, Action: group},
		{PeerID: operator, Action: group, Out: true},
		{PeerID: &tg.PeerChat{ChatID: ordinaryID}, FromID: operator, Action: group},
		{PeerID: operator, FromID: &tg.PeerUser{UserID: botID}, Action: group},
		{PeerID: operator, Action: &tg.MessageActionRequestedPeer{ButtonID: 42, Peers: []tg.PeerClass{operator}}},
	} {
		update := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: msg}}}
		if err := dispatcher.Handle(t.Context(), update); err != nil {
			t.Fatal(err)
		}
	}
	if len(received) != 2 || received[0] != (ChatSharedEvent{operatorID, ChannelMarkedID(channelID), -42}) ||
		received[1] != (ChatSharedEvent{operatorID, ChatMarkedID(ordinaryID), 42}) {
		t.Fatalf("unexpected chat shares: %+v", received)
	}
}
