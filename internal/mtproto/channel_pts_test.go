package mtproto

import (
	"context"
	"testing"

	"github.com/gotd/td/tg"
)

func TestDispatcherPreservesChannelMutationPTS(t *testing.T) {
	dispatcher := NewDispatcher(nil, nil)
	ctx := t.Context()
	const channelID = 12345678
	msg := &tg.Message{ID: 9, PeerID: &tg.PeerChannel{ChannelID: channelID}, Date: 1770000000, Message: "fixture"}
	var added, edited *IncomingMessage
	var deleted DeletedMessagesEvent
	dispatcher.OnNewMessage(func(_ context.Context, msg *IncomingMessage) { added = msg })
	dispatcher.OnMessageEdited(func(_ context.Context, msg *IncomingMessage) { edited = msg })
	dispatcher.OnMessageDeleted(func(_ context.Context, ev DeletedMessagesEvent) { deleted = ev })

	if err := dispatcher.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewChannelMessage{Message: msg, Pts: 101},
		&tg.UpdateEditChannelMessage{Message: msg, Pts: 102},
		&tg.UpdateDeleteChannelMessages{ChannelID: channelID, Messages: []int{9}, Pts: 103},
	}}); err != nil {
		t.Fatal(err)
	}
	if added == nil || edited == nil || added.ChannelPTS != 101 || edited.ChannelPTS != 102 ||
		deleted.ChannelPTS != 103 || deleted.ChatID != ChannelMarkedID(channelID) {
		t.Fatalf("lost channel update sequence: %v %v %+v", added, edited, deleted)
	}
}
