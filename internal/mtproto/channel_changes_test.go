// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mtproto

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestFetchChannelMessageRequiresAnExactSnapshot(t *testing.T) {
	const channelID int64 = 1234567890
	chat := ChannelMarkedID(channelID)
	channel := &tg.Channel{ID: channelID, Broadcast: true, Title: "Fixture", Photo: &tg.ChatPhotoEmpty{}}
	channel.SetAccessHash(123)
	peer := &tg.PeerChannel{ChannelID: channelID}
	items := []tg.MessageClass{&tg.Message{ID: 4, PeerID: peer, Date: 1770000000, Message: "current", Post: true}}
	wanted := []int{4}
	rpc := NewClientFromInvoker(mockInvokerFunc(func(_ context.Context, input bin.Encoder, out bin.Decoder) error {
		req, ok := input.(*tg.ChannelsGetMessagesRequest)
		if !ok || req.Channel.(*tg.InputChannel).ChannelID != channelID || len(req.ID) != len(wanted) {
			t.Fatalf("unexpected target message request: %+v", input)
		}
		for i, id := range req.ID {
			if id.(*tg.InputMessageID).ID != wanted[i] {
				t.Fatalf("incorrect channel message IDs: %+v", req.ID)
			}
		}
		return encodeReply(out, &tg.MessagesChannelMessages{Pts: 100, Messages: items, Chats: []tg.ChatClass{channel}})
	}), WithSelf(81, "bot"))
	rpc.Peers().ApplyUsersChats(nil, []tg.ChatClass{channel})

	message, err := rpc.FetchChannelMessage(t.Context(), chat, "", 4)
	if err != nil || message == nil || message.ChatID != chat || message.Text != "current" {
		t.Fatalf("target message: %+v %v", message, err)
	}
	items = []tg.MessageClass{&tg.MessageEmpty{ID: 4}}
	if message, err = rpc.FetchChannelMessage(t.Context(), chat, "", 4); err != nil || message != nil {
		t.Fatalf("explicitly empty target: %+v %v", message, err)
	}
	items = nil
	if _, err = rpc.FetchChannelMessage(t.Context(), chat, "", 4); err == nil {
		t.Fatal("accepted an incomplete response as a deletion")
	}
	items = []tg.MessageClass{&tg.Message{ID: 4, PeerID: &tg.PeerChannel{ChannelID: channelID + 1}, Date: 1770000000, Post: true}}
	if _, err = rpc.FetchChannelMessage(t.Context(), chat, "", 4); err == nil {
		t.Fatal("accepted another channel's message")
	}
	wanted = []int{4, 5}
	items = []tg.MessageClass{&tg.MessageEmpty{ID: 5}, &tg.Message{ID: 4, PeerID: peer, Date: 1770000000, Message: "current", Post: true}}
	snapshot, err := rpc.FetchChannelSnapshot(t.Context(), chat, "", []int64{4, 5})
	if err != nil || snapshot.PTS != 100 || !slices.Equal(snapshot.Missing, []int64{5}) ||
		len(snapshot.Messages) != 1 || snapshot.Messages[0].ID != 4 {
		t.Fatalf("batch snapshot: %+v %v", snapshot, err)
	}
	items[1] = &tg.MessageEmpty{ID: 5}
	if _, err = rpc.FetchChannelSnapshot(t.Context(), chat, "", []int64{4, 5}); err == nil {
		t.Fatal("accepted a duplicate reply as a complete snapshot")
	}
}

func TestFetchChannelChangesReadsCurrentSnapshot(t *testing.T) {
	const id int64 = 1234567890
	chat := ChannelMarkedID(id)
	channel := &tg.Channel{ID: id, Broadcast: true, Title: "Fixture", Photo: &tg.ChatPhotoEmpty{}}
	channel.SetAccessHash(1234)
	message := func(channel int64, id int, text string) *tg.Message {
		return &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: channel}, Date: 1770000000, Message: text, Post: true}
	}
	snapshotPTS := 120
	rpc := NewClientFromInvoker(mockInvokerFunc(func(_ context.Context, input bin.Encoder, out bin.Decoder) error {
		switch req := input.(type) {
		case *tg.ChannelsGetFullChannelRequest:
			return encodeReply(out, &tg.MessagesChatFull{FullChat: &tg.ChannelFull{ID: id, Pts: 100, ChatPhoto: &tg.PhotoEmpty{}}, Chats: []tg.ChatClass{channel}})
		case *tg.UpdatesGetChannelDifferenceRequest:
			if req.Force || req.Channel.(*tg.InputChannel).ChannelID != id {
				t.Fatalf("invalid channel difference request: %+v", req)
			}
			switch req.Pts {
			case 100:
				return encodeReply(out, &tg.UpdatesChannelDifference{
					Pts:         112,
					NewMessages: []tg.MessageClass{message(id, 4, "old"), message(id, 6, "deleted before snapshot")},
					OtherUpdates: []tg.UpdateClass{
						&tg.UpdateEditChannelMessage{Message: message(id, 4, "intermediate"), Pts: 109, PtsCount: 1},
						&tg.UpdateDeleteChannelMessages{ChannelID: id, Messages: []int{6, 9}, Pts: 110, PtsCount: 1},
						&tg.UpdateDeleteChannelMessages{ChannelID: id + 1, Messages: []int{4}, Pts: 112, PtsCount: 1},
					},
				})
			case 112:
				empty := &tg.UpdatesChannelDifferenceEmpty{Pts: 120, Final: true}
				empty.SetTimeout(30)
				return encodeReply(out, empty)
			case 120:
				return encodeReply(out, &tg.UpdatesChannelDifferenceTooLong{
					Final: true, Dialog: &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: id}},
				})
			case 121, 122:
				peer := id
				if req.Pts == 122 {
					peer++
				}
				dialog := &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: peer}, TopMessage: 41}
				dialog.SetPts(250)
				return encodeReply(out, &tg.UpdatesChannelDifferenceTooLong{Final: true, Dialog: dialog})
			}
		case *tg.ChannelsGetMessagesRequest:
			if len(req.ID) != 1 || req.ID[0].(*tg.InputMessageID).ID != 4 {
				t.Fatalf("incorrect snapshot request: %+v", req.ID)
			}
			latest := message(id, 4, "newest edit")
			latest.SetEditDate(latest.Date)
			return encodeReply(out, &tg.MessagesChannelMessages{Pts: snapshotPTS, Messages: []tg.MessageClass{latest}, Chats: []tg.ChatClass{channel}})
		}
		return fmt.Errorf("unexpected MTProto request %T", input)
	}), WithSelf(81, "bot"))
	rpc.Peers().ApplyUsersChats(nil, []tg.ChatClass{channel})

	baseline, err := rpc.FetchChannelChanges(t.Context(), chat, "", 0)
	if err != nil || baseline.PTS != 100 || !baseline.Final || len(baseline.Messages) != 0 {
		t.Fatalf("invalid starting position: %+v, %v", baseline, err)
	}
	got, err := rpc.FetchChannelChanges(t.Context(), chat, "", baseline.PTS)
	if err != nil || got.PTS != 112 || got.SnapshotPTS != 120 || got.Final ||
		len(got.Messages) != 1 || got.Messages[0].Text != "newest edit" || !got.Messages[0].IsBroadcast ||
		!slices.Equal(got.Deleted, []int{6, 9}) {
		t.Fatalf("incorrect recovered changes: %+v, %v", got, err)
	}
	empty, err := rpc.FetchChannelChanges(t.Context(), chat, "", got.PTS)
	if err != nil || !empty.Final || empty.PTS != 120 || empty.RetryAfter != 30*time.Second {
		t.Fatalf("incorrect empty response: %+v, %v", empty, err)
	}
	gap, err := rpc.FetchChannelChanges(t.Context(), chat, "", empty.PTS)
	if err != nil || !gap.HistoryGap || gap.GapAnchor != nil || gap.PTS != empty.PTS || len(gap.Messages) != 0 {
		t.Fatalf("expired history looked complete: %+v, %v", gap, err)
	}
	gap, err = rpc.FetchChannelChanges(t.Context(), chat, "", 121)
	if err != nil || !gap.HistoryGap || gap.PTS != 121 ||
		gap.GapAnchor == nil || *gap.GapAnchor != (ChannelHistoryAnchor{PTS: 250, TopMessageID: 41}) {
		t.Fatalf("wrong history anchor: %+v, %v", gap, err)
	}
	gap, err = rpc.FetchChannelChanges(t.Context(), chat, "", 122)
	if err != nil || !gap.HistoryGap || gap.GapAnchor != nil || gap.PTS != 122 {
		t.Fatalf("accepted history anchor for another channel: %+v, %v", gap, err)
	}
	snapshotPTS = 111
	if _, err := rpc.FetchChannelChanges(t.Context(), chat, "", 100); err == nil {
		t.Fatal("accepted a message snapshot older than the channel difference")
	}
}
