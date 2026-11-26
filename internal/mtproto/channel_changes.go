// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mtproto

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/gotd/td/tg"
)

type ChannelChanges struct {
	PTS         int64
	SnapshotPTS int64
	Final       bool
	HistoryGap  bool
	RetryAfter  time.Duration
	Messages    []*IncomingMessage
	Deleted     []int
}

// FetchChannelChanges reads an authorized broadcast's channel PTS without
// opening a receiver or advancing the client's own update manager.
func (c *Client) FetchChannelChanges(ctx context.Context, chatID int64, username string, pts int64) (ChannelChanges, error) {
	api := c.API()
	if api == nil || pts < 0 || pts > math.MaxInt32 {
		return ChannelChanges{}, errors.New("invalid Telegram channel state")
	}
	peer, err := c.Peers().ResolveInputChannel(ctx, api, chatID)
	if err != nil && username != "" {
		peer, err = c.Peers().ResolveInputChannel(ctx, api, username)
	}
	if err != nil {
		return ChannelChanges{}, err
	}
	input, ok := peer.(*tg.InputChannel)
	if !ok || input == nil || input.ChannelID <= 0 || ChannelMarkedID(input.ChannelID) != chatID {
		return ChannelChanges{}, errors.New("Telegram channel identity changed")
	}
	if pts == 0 {
		res, err := api.ChannelsGetFullChannel(ctx, input)
		if err != nil {
			return ChannelChanges{}, err
		}
		full, ok := res.FullChat.(*tg.ChannelFull)
		if !ok || full.ID != input.ChannelID || full.Pts < 1 {
			return ChannelChanges{}, errors.New("Telegram channel has no baseline")
		}
		c.Peers().ApplyUsersChats(res.Users, res.Chats)
		return ChannelChanges{PTS: int64(full.Pts), Final: true}, nil
	}

	diff, err := api.UpdatesGetChannelDifference(ctx, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: input, Pts: int(pts), Limit: 100, Filter: &tg.ChannelMessagesFilterEmpty{},
	})
	if err != nil {
		return ChannelChanges{}, err
	}
	switch v := diff.(type) {
	case *tg.UpdatesChannelDifferenceEmpty:
		timeout, _ := v.GetTimeout()
		return ChannelChanges{PTS: int64(v.Pts), Final: v.Final, RetryAfter: telegramChannelDelay(timeout)}, nil
	case *tg.UpdatesChannelDifferenceTooLong:
		timeout, _ := v.GetTimeout()
		return ChannelChanges{PTS: pts, HistoryGap: true, RetryAfter: telegramChannelDelay(timeout)}, nil
	case *tg.UpdatesChannelDifference:
		timeout, _ := v.GetTimeout()
		result := ChannelChanges{PTS: int64(v.Pts), Final: v.Final, RetryAfter: telegramChannelDelay(timeout)}
		if err := c.loadChannelChanges(ctx, api, input, chatID, v, &result); err != nil {
			return ChannelChanges{}, err
		}
		return result, nil
	default:
		return ChannelChanges{}, errors.New("unexpected Telegram channel difference")
	}
}

func telegramChannelDelay(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

func (c *Client) loadChannelChanges(ctx context.Context, api *tg.Client, input *tg.InputChannel, chatID int64, diff *tg.UpdatesChannelDifference, result *ChannelChanges) error {
	ids, deleted := map[int]struct{}{}, map[int]struct{}{}
	add := func(mc tg.MessageClass) {
		if m, ok := mc.(*tg.Message); ok && m != nil && m.ID > 0 && PeerMarkedID(m.PeerID) == chatID {
			ids[m.ID] = struct{}{}
		}
	}
	for _, m := range diff.NewMessages {
		add(m)
	}
	for _, change := range diff.OtherUpdates {
		switch u := change.(type) {
		case *tg.UpdateNewChannelMessage:
			add(u.Message)
		case *tg.UpdateEditChannelMessage:
			add(u.Message)
		case *tg.UpdateDeleteChannelMessages:
			if u.ChannelID == input.ChannelID {
				for _, id := range u.Messages {
					if id > 0 {
						deleted[id] = struct{}{}
					}
				}
			}
		}
	}
	for id := range deleted {
		delete(ids, id)
		result.Deleted = append(result.Deleted, id)
	}
	slices.Sort(result.Deleted)
	if len(ids) == 0 {
		return nil
	}
	// Difference pages may end before the latest edit. Read current content
	// so two edits in the same second cannot replay an older intermediate body.
	wanted := make([]int, 0, len(ids))
	for id := range ids {
		wanted = append(wanted, id)
	}
	slices.Sort(wanted)
	request := make([]tg.InputMessageClass, 0, len(wanted))
	for _, id := range wanted {
		request = append(request, &tg.InputMessageID{ID: id})
	}
	res, err := api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: input, ID: request})
	if err != nil {
		return err
	}
	snapshot, ok := res.(*tg.MessagesChannelMessages)
	if !ok || int64(snapshot.Pts) < result.PTS {
		return errors.New("Telegram returned an older channel snapshot")
	}
	c.Peers().ApplyUsersChats(snapshot.Users, snapshot.Chats)
	entities := tg.EntitiesFrom(snapshot.Users, snapshot.Chats)
	result.SnapshotPTS = int64(snapshot.Pts)
	for _, item := range snapshot.Messages {
		msg, ok := item.(*tg.Message)
		if !ok || msg == nil {
			// An empty message is not evidence of a deletion. The explicit
			// deletion event will be handled even if it arrives on a later page.
			continue
		}
		if _, wanted := ids[msg.ID]; !wanted || PeerMarkedID(msg.PeerID) != chatID {
			return errors.New("Telegram channel snapshot contains an unrelated message")
		}
		result.Messages = append(result.Messages, convertTGMessage(msg, entities, c.Peers(), c.SelfID()))
		delete(ids, msg.ID)
	}
	return nil
}
