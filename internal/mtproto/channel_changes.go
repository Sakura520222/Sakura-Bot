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
	"github.com/gotd/td/tgerr"
)

type ChannelChanges struct {
	PTS         int64
	SnapshotPTS int64
	Final       bool
	HistoryGap  bool
	GapAnchor   *ChannelHistoryAnchor
	RetryAfter  time.Duration
	Messages    []*IncomingMessage
	Deleted     []int
}

type ChannelHistoryAnchor struct {
	PTS          int64
	TopMessageID int64
}

type ChannelSnapshot struct {
	PTS      int64
	Messages []*IncomingMessage
	Missing  []int64
}

// FetchChannelChanges reads an authorized broadcast's channel PTS without
// opening a receiver or advancing the client's own update manager.
func (c *Client) FetchChannelChanges(ctx context.Context, chatID int64, username string, pts int64) (ChannelChanges, error) {
	api := c.API()
	if api == nil || pts < 0 || pts > math.MaxInt32 {
		return ChannelChanges{}, errors.New("invalid Telegram channel state")
	}
	input, err := c.channelInput(ctx, api, chatID, username)
	if err != nil {
		return ChannelChanges{}, err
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
		gap := ChannelChanges{PTS: pts, HistoryGap: true, RetryAfter: telegramChannelDelay(timeout)}
		if dialog, ok := v.Dialog.(*tg.Dialog); ok && dialog != nil && PeerMarkedID(dialog.Peer) == chatID {
			if latest, ok := dialog.GetPts(); ok && int64(latest) > pts && dialog.TopMessage >= 0 {
				gap.GapAnchor = &ChannelHistoryAnchor{PTS: int64(latest), TopMessageID: int64(dialog.TopMessage)}
			}
		}
		return gap, nil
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

func (c *Client) channelInput(ctx context.Context, api *tg.Client, chatID int64, username string) (*tg.InputChannel, error) {
	peer, err := c.Peers().ResolveInputChannel(ctx, api, chatID)
	if err != nil && username != "" {
		peer, err = c.Peers().ResolveInputChannel(ctx, api, username)
	}
	if err != nil {
		return nil, err
	}
	input, ok := peer.(*tg.InputChannel)
	if !ok || input == nil || input.ChannelID <= 0 || ChannelMarkedID(input.ChannelID) != chatID {
		return nil, errors.New("Telegram channel identity changed")
	}
	return input, nil
}

// FetchChannelMessage uses the same authenticated peer as the difference reader.
// A nil message with no error requires an explicit empty result for this ID.
func (c *Client) FetchChannelMessage(ctx context.Context, chatID int64, username string, messageID int64) (*IncomingMessage, error) {
	snapshot, err := c.FetchChannelSnapshot(ctx, chatID, username, []int64{messageID})
	if err != nil {
		return nil, err
	}
	if len(snapshot.Messages) == 1 {
		return snapshot.Messages[0], nil
	}
	if len(snapshot.Missing) == 1 {
		return nil, nil
	}
	return nil, errors.New("Telegram did not confirm the target channel message")
}

const ChannelSnapshotLimit = 100

// FetchChannelSnapshot verifies the chat and every requested ID. Service
// messages cover an ID without contributing content. Only MessageEmpty
// authoritatively covers an absent ID; an omitted response never does.
func (c *Client) FetchChannelSnapshot(ctx context.Context, chatID int64, username string, ids []int64) (ChannelSnapshot, error) {
	api := c.API()
	if api == nil || len(ids) == 0 || len(ids) > ChannelSnapshotLimit {
		return ChannelSnapshot{}, errors.New("invalid Telegram channel snapshot request")
	}
	input, err := c.channelInput(ctx, api, chatID, username)
	if err != nil {
		return ChannelSnapshot{}, err
	}
	wanted := make(map[int]bool, len(ids))
	request := make([]tg.InputMessageClass, 0, len(ids))
	for _, id := range ids {
		if id < 1 || id > math.MaxInt32 || wanted[int(id)] {
			return ChannelSnapshot{}, errors.New("invalid Telegram channel message ID")
		}
		wanted[int(id)] = true
		request = append(request, &tg.InputMessageID{ID: int(id)})
	}
	res, err := api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: input, ID: request})
	if err != nil {
		return ChannelSnapshot{}, err
	}
	snapshot, ok := res.(*tg.MessagesChannelMessages)
	if !ok || snapshot.Pts <= 0 || len(snapshot.Messages) != len(ids) {
		return ChannelSnapshot{}, errors.New("incomplete Telegram channel snapshot")
	}
	c.Peers().ApplyUsersChats(snapshot.Users, snapshot.Chats)
	entities := tg.EntitiesFrom(snapshot.Users, snapshot.Chats)
	result := ChannelSnapshot{PTS: int64(snapshot.Pts)}
	for _, raw := range snapshot.Messages {
		switch m := raw.(type) {
		case *tg.Message:
			if m != nil && wanted[m.ID] && PeerMarkedID(m.PeerID) == chatID {
				delete(wanted, m.ID)
				full, err := completeChannelRichMessage(ctx, api, input, chatID, m)
				if err != nil {
					return ChannelSnapshot{}, err
				}
				if full == nil {
					result.Missing = append(result.Missing, int64(m.ID))
					continue
				}
				result.Messages = append(result.Messages, convertTGMessage(full, entities, c.Peers(), c.SelfID()))
				continue
			}
		case *tg.MessageService:
			if m != nil && wanted[m.ID] && PeerMarkedID(m.PeerID) == chatID {
				delete(wanted, m.ID)
				continue
			}
		case *tg.MessageEmpty:
			if m != nil && wanted[m.ID] && (m.PeerID == nil || PeerMarkedID(m.PeerID) == chatID) {
				delete(wanted, m.ID)
				result.Missing = append(result.Missing, int64(m.ID))
				continue
			}
		}
		return ChannelSnapshot{}, errors.New("Telegram channel snapshot contains an unrelated message")
	}
	return result, nil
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
		full, err := completeChannelRichMessage(ctx, api, input, chatID, msg)
		if err != nil {
			return err
		}
		if full != nil {
			result.Messages = append(result.Messages, convertTGMessage(full, entities, c.Peers(), c.SelfID()))
		}
		delete(ids, msg.ID)
	}
	return nil
}

func completeChannelRichMessage(ctx context.Context, api *tg.Client, channel *tg.InputChannel, chatID int64, message *tg.Message) (*tg.Message, error) {
	rich, ok := message.GetRichMessage()
	if !ok || !rich.Part || message.Noforwards {
		return message, nil
	}
	res, err := api.MessagesGetRichMessage(ctx, &tg.MessagesGetRichMessageRequest{
		Peer: &tg.InputPeerChannel{ChannelID: channel.ChannelID, AccessHash: channel.AccessHash}, ID: message.ID,
	})
	if tgerr.Is(err, "MESSAGE_ID_INVALID") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result, ok := res.(interface{ GetMessages() []tg.MessageClass })
	if !ok || len(result.GetMessages()) != 1 {
		return nil, errors.New("Telegram returned an incomplete Rich message")
	}
	switch full := result.GetMessages()[0].(type) {
	case *tg.MessageEmpty:
		if full != nil && full.ID == message.ID && (full.PeerID == nil || PeerMarkedID(full.PeerID) == chatID) {
			return nil, nil
		}
	case *tg.Message:
		if full == nil || full.ID != message.ID || PeerMarkedID(full.PeerID) != chatID {
			break
		}
		doc, stillRich := full.GetRichMessage()
		if full.Noforwards || !stillRich || !doc.Part {
			return full, nil
		}
	}
	return nil, errors.New("Telegram returned an unrelated or partial Rich message")
}
