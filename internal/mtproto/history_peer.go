// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mtproto

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// ErrPublicHistoryPeer indicates that the resolver did not verify the expected channel.
var ErrPublicHistoryPeer = errors.New("could not verify the exact public history channel")
var ErrPrivateHistoryPeer = errors.New("could not verify the exact private history channel")

var publicHistoryUsername = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// PreparePublicHistoryPeer warms the exact channel on this client. Its caller
// supplies a username from a live, authorized lookup of the expected channel.
func (c *Client) PreparePublicHistoryPeer(ctx context.Context, expected int64, username string) error {
	kind, rawID := ParseMarkedPeerID(expected)
	if kind != PeerKindChannel || ChannelMarkedID(rawID) != expected || rawID <= 0 {
		return ErrPublicHistoryPeer
	}
	peers := c.Peers()
	if cached, ok := peers.GetByMarkedID(expected); ok && cached.Kind == PeerKindChannel && cached.RawID == rawID && cached.HasAccessHash && cached.AccessHash != 0 {
		return nil
	}
	username = strings.ToLower(username)
	if !publicHistoryUsername.MatchString(username) {
		return ErrPublicHistoryPeer
	}
	api := c.API()
	if api == nil {
		return errors.New("mtproto client not initialized")
	}
	resolved, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: username})
	if err != nil {
		return normalizeCallError(err)
	}
	channel := exactPublicHistoryChannel(resolved, rawID)
	if channel == nil {
		return ErrPublicHistoryPeer
	}
	if c.API() != api || !c.IsConnected() {
		return errors.New("mtproto client disconnected during peer verification")
	}
	peers.ApplyUsersChats(nil, []tg.ChatClass{channel})
	return nil
}

func exactPublicHistoryChannel(resolved *tg.ContactsResolvedPeer, rawID int64) *tg.Channel {
	if resolved == nil {
		return nil
	}
	peer, ok := resolved.Peer.(*tg.PeerChannel)
	if !ok || peer == nil || peer.ChannelID != rawID {
		return nil
	}
	return exactHistoryBroadcast(resolved.Chats, rawID)
}

func exactHistoryBroadcast(chats []tg.ChatClass, rawID int64) *tg.Channel {
	for _, entity := range chats {
		ch, ok := entity.(*tg.Channel)
		if !ok || ch == nil || ch.ID != rawID {
			continue
		}
		hash, hasHash := ch.GetAccessHash()
		if ch.Min || !ch.Broadcast || ch.Megagroup || ch.Noforwards || ch.Restricted || !hasHash || hash == 0 {
			return nil
		}
		return ch
	}
	return nil
}

// GetPrivateHistoryMessages accepts an already authorized channel ID. Both
// history reads and the optional peer lookup use this exact Bot login. An
// access hash from another login or from a device is never used for recovery.
func (c *Client) GetPrivateHistoryMessages(ctx context.Context, botID, expected int64, ids []int) ([]*IncomingMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	kind, rawID := ParseMarkedPeerID(expected)
	api := c.API()
	if kind != PeerKindChannel || rawID <= 0 || ChannelMarkedID(rawID) != expected ||
		api == nil || botID <= 0 || !c.IsConnected() || c.SelfID() != botID {
		return nil, ErrPrivateHistoryPeer
	}
	peer := &tg.InputPeerChannel{ChannelID: rawID}
	if cached, ok := c.Peers().GetByMarkedID(expected); ok && cached.Kind == PeerKindChannel && cached.RawID == rawID && cached.HasAccessHash {
		peer.AccessHash = cached.AccessHash
	}
	result, err := fetchHistoryMessages(ctx, api, peer, ids)
	var verified *tg.Channel
	if err != nil && peer.AccessHash == 0 && tgerr.Is(err, "CHANNEL_INVALID") && ctx.Err() == nil {
		if c.API() != api || !c.IsConnected() || c.SelfID() != botID {
			return nil, ErrPrivateHistoryPeer
		}
		// Telegram allows an authenticated Bot to use a zero hash when it
		// has not learned a full hash for an exact channel in this login.
		response, probeErr := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: rawID}})
		if probeErr != nil {
			return nil, normalizeCallError(probeErr)
		}
		var chats []tg.ChatClass
		switch value := response.(type) {
		case *tg.MessagesChats:
			chats = value.Chats
		case *tg.MessagesChatsSlice:
			chats = value.Chats
		}
		verified = exactHistoryBroadcast(chats, rawID)
		if verified == nil || verified.Left || verified.Gigagroup || verified.Monoforum ||
			c.API() != api || !c.IsConnected() || c.SelfID() != botID {
			return nil, ErrPrivateHistoryPeer
		}
		peer.AccessHash = verified.AccessHash
		result, err = fetchHistoryMessages(ctx, api, peer, ids)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.raw != api || !c.IsConnected() || c.SelfID() != botID {
		return nil, ErrPrivateHistoryPeer
	}
	if verified != nil {
		c.peers.ApplyUsersChats(nil, []tg.ChatClass{verified})
	}
	return decodeHistoryMessages(result, c.peers, botID), nil
}
