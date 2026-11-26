// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mtproto

import (
	"context"
	"errors"
	"math"

	"github.com/gotd/td/tg"
)

var ErrInvalidChannelForward = errors.New("invalid channel forward request")
var ErrUnconfirmedChannelForward = errors.New("channel forward receipt is incomplete or mismatched")

// ForwardChannel forwards with caller-owned idempotency keys. Callers use the
// returned correlations to read and verify the target posts.
func (c *Client) ForwardChannel(ctx context.Context, from, to tg.InputPeerChannel, ids []int, randomIDs []int64) ([]int64, error) {
	api := c.API()
	if api == nil || from.ChannelID <= 0 || to.ChannelID <= 0 || from.ChannelID == to.ChannelID ||
		from.AccessHash == 0 || to.AccessHash == 0 || len(ids) == 0 || len(ids) > 10 || len(ids) != len(randomIDs) {
		return nil, ErrInvalidChannelForward
	}
	keys := make(map[int64]struct{}, len(randomIDs))
	previous := 0
	for i, id := range ids {
		key := randomIDs[i]
		if id <= previous || id > math.MaxInt32 || key == 0 {
			return nil, ErrInvalidChannelForward
		}
		if _, exists := keys[key]; exists {
			return nil, ErrInvalidChannelForward
		}
		previous = id
		keys[key] = struct{}{}
	}
	updates, err := c.forwardInputMessages(ctx, api, &from, &to, ids, randomIDs)
	if err != nil {
		return nil, err
	}
	return channelForwardReceipt(updates, ChannelMarkedID(to.ChannelID), randomIDs, keys)
}

func channelForwardReceipt(updates tg.UpdatesClass, chat int64, keys []int64, expected map[int64]struct{}) ([]int64, error) {
	var batch []tg.UpdateClass
	switch v := updates.(type) {
	case *tg.Updates:
		batch = v.Updates
	case *tg.UpdatesCombined:
		batch = v.Updates
	default:
		return nil, ErrUnconfirmedChannelForward
	}
	ids := make(map[int64]int64, len(keys))
	posts := make(map[int64]bool, len(keys))
	reported := make(map[int64]bool, len(keys))
	for _, update := range batch {
		switch v := update.(type) {
		case *tg.UpdateMessageID:
			if _, belongs := expected[v.RandomID]; !belongs {
				continue
			}
			if v.ID <= 0 || v.ID > math.MaxInt32 || ids[v.RandomID] != 0 {
				return nil, ErrUnconfirmedChannelForward
			}
			ids[v.RandomID] = int64(v.ID)
		case *tg.UpdateNewChannelMessage:
			if m, ok := v.Message.(*tg.Message); ok && m != nil {
				reported[int64(m.ID)] = true
				if _, isForward := m.GetFwdFrom(); isForward && PeerMarkedID(m.PeerID) == chat {
					posts[int64(m.ID)] = true
				}
			}
		}
	}
	out := make([]int64, 0, len(keys))
	seen := make(map[int64]bool, len(keys))
	for _, key := range keys {
		id := ids[key]
		if id == 0 || seen[id] || reported[id] && !posts[id] {
			return nil, ErrUnconfirmedChannelForward
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}
