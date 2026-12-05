// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mtproto

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/gotd/td/tg"
)

// ErrPublicHistoryPeer indicates that the resolver did not verify the expected channel.
var ErrPublicHistoryPeer = errors.New("could not verify the exact public history channel")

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
	for _, entity := range resolved.Chats {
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
