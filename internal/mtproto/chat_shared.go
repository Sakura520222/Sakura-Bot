// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"math"

	"github.com/gotd/td/tg"
)

type ChatSharedEvent struct {
	TelegramUserID int64
	TelegramChatID int64
	RequestID      int32
}

func chatSharedEvent(msg *tg.MessageService, selfID int64) (ChatSharedEvent, bool) {
	peer, ok := msg.PeerID.(*tg.PeerUser)
	if msg.Out || !ok || peer.UserID <= 0 || peer.UserID == selfID {
		return ChatSharedEvent{}, false
	}
	if msg.FromID != nil && PeerMarkedID(msg.FromID) != peer.UserID {
		return ChatSharedEvent{}, false
	}

	var buttonID int
	var chatID int64
	switch action := msg.Action.(type) {
	case *tg.MessageActionRequestedPeer:
		if len(action.Peers) == 1 {
			buttonID = action.ButtonID
			chatID = PeerMarkedID(action.Peers[0])
		}
	case *tg.MessageActionRequestedPeerSentMe:
		if len(action.Peers) == 1 {
			buttonID = action.ButtonID
			switch shared := action.Peers[0].(type) {
			case *tg.RequestedPeerChat:
				chatID = ChatMarkedID(shared.ChatID)
			case *tg.RequestedPeerChannel:
				chatID = ChannelMarkedID(shared.ChannelID)
			}
		}
	}
	if chatID >= 0 || buttonID <= math.MinInt32 || buttonID > math.MaxInt32 || buttonID == 0 {
		return ChatSharedEvent{}, false
	}
	return ChatSharedEvent{TelegramUserID: peer.UserID, TelegramChatID: chatID, RequestID: int32(buttonID)}, true
}
