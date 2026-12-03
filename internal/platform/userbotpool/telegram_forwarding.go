// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func (t Telegram) ReadForwarding(ctx context.Context, access Access, work distribution.ReconciliationWork, cached Peer, read replayForwarding) (forwardPage, error) {
	if work.Rule.External == nil || read == nil {
		return forwardPage{}, ErrInput
	}
	call, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	var page forwardPage
	next, err := t.run(call, access, func(c context.Context, api *tg.Client) error {
		var err error
		client := mtproto.NewClientFromTG(api, mtproto.WithSelf(access.Expected, ""))
		page, err = readForwardingPage(c, client, work, cached, read)
		if err == nil && t.live != nil {
			switch page.result.State {
			case distribution.ReconciliationCurrent:
				if t.live.shortPoll[work.Rule.ID] {
					page.result.Delay = max(time.Second, page.result.Earliest)
				}
				page.result.Earliest = 0
			case distribution.ReconciliationPaging, distribution.ReconciliationBackfill:
				page.result.Earliest = 0
			}
		}
		return err
	})
	page.next = next
	return page, err
}

func readForwardingPage(ctx context.Context, client *mtproto.Client, work distribution.ReconciliationWork, cached Peer, read replayForwarding) (forwardPage, error) {
	var page forwardPage
	api, origin := client.API(), work.Rule.External
	channel, name, peer, err := verifiedPublicChannel(ctx, api, *origin, cached)
	if err != nil {
		return page, err
	}
	page.peer, page.name = peer, name
	if work.PTS == 0 && work.Backfill.PTS == 0 {
		page.result, err = initialForwardingRange(ctx, api, peer, work.Rule.Since)
	} else {
		client.Peers().ApplyUsersChats(nil, []tg.ChatClass{channel})
		page.result, err = read(ctx, client, name)
	}
	if err == nil {
		_, page.name, page.peer, err = verifiedPublicChannel(ctx, api, *origin, peer)
	}
	return page, err
}

func verifiedPublicChannel(ctx context.Context, api *tg.Client, origin distribution.ExternalSource, cached Peer) (*tg.Channel, string, Peer, error) {
	kind, rawID := mtproto.ParseMarkedPeerID(origin.ChatID)
	if kind != mtproto.PeerKindChannel || rawID <= 0 {
		return nil, "", Peer{}, ErrProtected
	}
	if cached.ID == rawID && cached.Hash != 0 {
		channel, name, peer, err := checkPublicChannel(ctx, api, cached)
		if !invalidCachedChannelPeer(err) {
			return channel, name, peer, err
		}
	}
	resolved, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: origin.Username})
	if tgerr.Is(err, "USERNAME_NOT_OCCUPIED", "USERNAME_INVALID") {
		return nil, "", Peer{}, ErrProtected
	}
	if err != nil {
		return nil, "", Peer{}, err
	}
	if resolved == nil || mtproto.PeerMarkedID(resolved.Peer) != origin.ChatID {
		return nil, "", Peer{}, ErrProtected
	}
	peer := channelPeerFromChats(resolved.Chats, rawID)
	if peer.Hash == 0 {
		return nil, "", Peer{}, ErrProtected
	}
	return checkPublicChannel(ctx, api, peer)
}

func checkPublicChannel(ctx context.Context, api *tg.Client, peer Peer) (*tg.Channel, string, Peer, error) {
	res, err := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: peer.ID, AccessHash: peer.Hash}})
	if err != nil {
		return nil, "", Peer{}, err
	}
	for _, v := range res.GetChats() {
		ch, ok := v.(*tg.Channel)
		if !ok || ch == nil || ch.ID != peer.ID {
			continue
		}
		name := distribution.PublicChannelUsername(ch.Username)
		if name == "" {
			for _, alias := range ch.Usernames {
				if alias.Active {
					name = distribution.PublicChannelUsername(alias.Username)
					if name != "" {
						break
					}
				}
			}
		}
		if ch.Min || !ch.Broadcast || ch.Noforwards || ch.Restricted || name == "" {
			break
		}
		if h, ok := ch.GetAccessHash(); ok {
			peer.Hash = h
		} else {
			ch.SetAccessHash(peer.Hash)
		}
		return ch, name, peer, nil
	}
	return nil, "", Peer{}, ErrProtected
}

func initialForwardingRange(ctx context.Context, api *tg.Client, peer Peer, since int64) (distribution.ReconciliationResult, error) {
	if since <= 0 || since > math.MaxInt32 {
		return distribution.ReconciliationResult{}, distribution.ErrRule
	}
	latest, pts, err := publicHistoryBound(ctx, api, peer, 0)
	if err != nil {
		return distribution.ReconciliationResult{}, err
	}
	var older int64
	if latest > 0 {
		older, _, err = publicHistoryBound(ctx, api, peer, int(since))
		if err != nil {
			return distribution.ReconciliationResult{}, err
		}
	}
	return distribution.ReconciliationResult{
		State: distribution.ReconciliationBackfill, Delay: time.Second,
		Anchor:       &mtproto.ChannelHistoryAnchor{PTS: pts, TopMessageID: latest},
		StartAfterID: min(older, latest),
	}, nil
}

func publicHistoryBound(ctx context.Context, api *tg.Client, peer Peer, before int) (int64, int64, error) {
	res, err := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
		Peer: &tg.InputPeerChannel{ChannelID: peer.ID, AccessHash: peer.Hash}, Limit: 1, OffsetDate: before,
	})
	if err != nil {
		return 0, 0, err
	}
	page, ok := res.(*tg.MessagesChannelMessages)
	if !ok || page.Pts <= 0 || len(page.Messages) > 1 {
		return 0, 0, errors.New("Telegram did not return a public channel history bound")
	}
	if len(page.Messages) == 0 {
		return 0, int64(page.Pts), nil
	}
	var id, date int
	var chat tg.PeerClass
	switch m := page.Messages[0].(type) {
	case *tg.Message:
		id, date, chat = m.ID, m.Date, m.PeerID
	case *tg.MessageService:
		id, date, chat = m.ID, m.Date, m.PeerID
	}
	if id <= 0 || id > math.MaxInt32 || mtproto.PeerMarkedID(chat) != mtproto.ChannelMarkedID(peer.ID) {
		return 0, 0, errors.New("Telegram history bound did not match the configured channel")
	}
	if before > 0 && (date <= 0 || date >= before) {
		return 0, int64(page.Pts), nil
	}
	return int64(id), int64(page.Pts), nil
}
