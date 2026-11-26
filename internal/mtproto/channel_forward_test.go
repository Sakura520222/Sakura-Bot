// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mtproto

import (
	"errors"
	"slices"
	"testing"

	"github.com/gotd/td/tg"
)

func TestNativeChannelReceiptRequiresKeyAndDestination(t *testing.T) {
	const destination = 1234567801
	keys := []int64{731, 742}
	expected := map[int64]struct{}{keys[0]: {}, keys[1]: {}}
	match := func(id int, channel int64, forward bool) *tg.UpdateNewChannelMessage {
		m := &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: channel}}
		if forward {
			m.SetFwdFrom(tg.MessageFwdHeader{Date: 1720000000, FromID: &tg.PeerChannel{ChannelID: 1234567890}, ChannelPost: 10})
		}
		return &tg.UpdateNewChannelMessage{Message: m}
	}
	first, second := &tg.UpdateMessageID{ID: 19, RandomID: keys[0]}, &tg.UpdateMessageID{ID: 38, RandomID: keys[1]}
	o := &tg.Updates{Updates: []tg.UpdateClass{match(38, destination, true), second, match(888, 1234567890, true), first, match(19, destination, true)}}
	ids, err := channelForwardReceipt(o, ChannelMarkedID(destination), keys, expected)
	if err != nil || !slices.Equal(ids, []int64{19, 38}) {
		t.Fatalf("forward receipts %v %v", ids, err)
	}
	keysOnly := &tg.Updates{Updates: []tg.UpdateClass{second, first}}
	if ids, err = channelForwardReceipt(keysOnly, ChannelMarkedID(destination), keys, expected); err != nil || !slices.Equal(ids, []int64{19, 38}) {
		t.Fatalf("key-only receipt could not be resolved for a target read: %v %v", ids, err)
	}
	for name, partial := range map[string][]tg.UpdateClass{
		"missing request key":     {second, match(19, destination, true), match(38, destination, true)},
		"wrong destination":       {first, second, match(19, destination+1, true), match(38, destination, true)},
		"no forwarded provenance": {first, second, match(19, destination, false), match(38, destination, true)},
		"duplicate request key":   {first, first, second, match(19, destination, true), match(38, destination, true)},
	} {
		t.Run(name, func(t *testing.T) {
			if ids, err := channelForwardReceipt(&tg.UpdatesCombined{Updates: partial}, ChannelMarkedID(destination), keys, expected); ids != nil || !errors.Is(err, ErrUnconfirmedChannelForward) {
				t.Fatalf("accepted ambiguous native receipt %v %v", ids, err)
			}
		})
	}
}
