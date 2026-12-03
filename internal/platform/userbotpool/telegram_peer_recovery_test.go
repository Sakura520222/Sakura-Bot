// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestPublicForwardingRefreshesOnlyInvalidCachedChannel(t *testing.T) {
	const id, stale, fresh int64 = 1234567891, 55, -81
	origin := distribution.ExternalSource{ChatID: mtproto.ChannelMarkedID(id), Username: "publicfixture"}
	for _, tc := range []struct {
		name, firstError, freshError, wantRPC string
		wrongID, protected, wantDenied        bool
		wantHashes                            []int64
		wantResolve                           int
	}{
		{name: "refresh", firstError: "CHANNEL_INVALID", wantHashes: []int64{stale, fresh}, wantResolve: 1},
		{name: "alias changed owner", firstError: "PEER_ID_INVALID", wrongID: true, wantDenied: true, wantHashes: []int64{stale}, wantResolve: 1},
		{name: "protection still applies", firstError: "ACCESS_HASH_INVALID", protected: true, wantDenied: true, wantHashes: []int64{stale, fresh}, wantResolve: 1},
		{name: "private is not a stale reference", firstError: "CHANNEL_PRIVATE", wantRPC: "CHANNEL_PRIVATE", wantHashes: []int64{stale}},
		{name: "fresh reference still rejected", firstError: "CHANNEL_INVALID", freshError: "CHANNEL_INVALID", wantRPC: "CHANNEL_INVALID", wantHashes: []int64{stale, fresh}, wantResolve: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			channel := &tg.Channel{ID: id, Username: origin.Username, Left: true, Broadcast: true, Noforwards: tc.protected}
			channel.SetAccessHash(fresh)
			var hashes []int64
			var resolves int
			api := tg.NewClient(telegram.InvokeFunc(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
				switch req := in.(type) {
				case *tg.ChannelsGetChannelsRequest:
					peer := req.ID[0].(*tg.InputChannel)
					if len(req.ID) != 1 || peer.ChannelID != id {
						t.Fatal("channel verification escaped the configured ID")
					}
					hashes = append(hashes, peer.AccessHash)
					if peer.AccessHash == stale {
						return tgerr.New(400, tc.firstError)
					}
					if tc.freshError != "" {
						return tgerr.New(400, tc.freshError)
					}
					out.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{channel}}
				case *tg.ContactsResolveUsernameRequest:
					resolves++
					if req.Username != origin.Username {
						t.Fatal("unexpected replacement username")
					}
					resolved := out.(*tg.ContactsResolvedPeer)
					owner := id
					if tc.wrongID {
						owner++
					}
					resolved.Peer = &tg.PeerChannel{ChannelID: owner}
					resolved.Chats = []tg.ChatClass{channel}
				default:
					t.Fatalf("unexpected RPC %T", in)
				}
				return nil
			}))
			_, name, peer, err := verifiedPublicChannel(t.Context(), api, origin, Peer{ID: id, Hash: stale})
			if !slices.Equal(hashes, tc.wantHashes) || resolves != tc.wantResolve {
				t.Fatalf("wrong recovery calls: hashes=%v resolves=%d err=%v", hashes, resolves, err)
			}
			switch {
			case tc.wantDenied:
				if !errors.Is(err, ErrProtected) || peer.Hash != 0 {
					t.Fatalf("misrouted or protected peer was accepted: %+v %v", peer, err)
				}
			case tc.wantRPC != "":
				if !tgerr.Is(err, tc.wantRPC) || peer.Hash != 0 {
					t.Fatalf("wrong verification error: %+v %v", peer, err)
				}
			default:
				if err != nil || name != origin.Username || peer != (Peer{ID: id, Hash: fresh}) {
					t.Fatalf("verified peer was not refreshed: %+v %v", peer, err)
				}
			}
		})
	}
}

func TestPrivateHistoryRefreshesJoinedPeerWithoutChangingCursor(t *testing.T) {
	const id, stale, fresh, newest int64 = 1234567890, 77, -99, -100
	chat := tenant.ManagedChat{TelegramChatID: mtproto.ChannelMarkedID(id)}
	for _, tc := range []struct {
		name, invite                         string
		folders                              []int
		left, revoked, inviteExpired, rotate bool
	}{
		{name: "selected invite before dialogs", invite: "known-invite"},
		{name: "expired invite and existing dialog", invite: "old-invite", folders: []int{0, 1}, inviteExpired: true},
		{name: "existing archived dialog", folders: []int{0, 1}},
		{name: "peer changes during page read", folders: []int{0, 1, 0, 1}, rotate: true},
		{name: "left channel cannot supply a peer", folders: []int{0, 1}, left: true},
		{name: "fresh peer still needs administrator rights", folders: []int{0, 1}, revoked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			joined := &tg.Channel{ID: id, Broadcast: true, Left: tc.left, Creator: true}
			joined.SetAccessHash(fresh)
			verified := *joined
			verified.Creator = !tc.revoked
			var appliedHashes []int64
			var folders []int
			invites, history := 0, 0
			api := tg.NewClient(telegram.InvokeFunc(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
				switch req := in.(type) {
				case *tg.ChannelsGetChannelsRequest:
					peer := req.ID[0].(*tg.InputChannel)
					if len(req.ID) != 1 || peer.ChannelID != id {
						t.Fatal("verification left the requested channel")
					}
					appliedHashes = append(appliedHashes, peer.AccessHash)
					if peer.AccessHash == stale || tc.rotate && history > 0 && peer.AccessHash == fresh {
						return tgerr.New(400, "CHANNEL_INVALID")
					}
					out.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{&verified}}
				case *tg.MessagesCheckChatInviteRequest:
					invites++
					if req.Hash != tc.invite || tc.invite == "" {
						t.Fatal("unexpected invite checked")
					}
					if tc.inviteExpired {
						return tgerr.New(400, "INVITE_HASH_EXPIRED")
					}
					out.(*tg.ChatInviteBox).ChatInvite = &tg.ChatInviteAlready{Chat: joined}
				case *tg.MessagesGetDialogsRequest:
					folders = append(folders, req.FolderID)
					var page tg.MessagesDialogs
					if req.FolderID == 1 {
						page.Dialogs = []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: id}}}
						page.Chats = []tg.ChatClass{joined}
					}
					out.(*tg.MessagesDialogsBox).Dialogs = &page
				case *tg.MessagesGetHistoryRequest:
					history++
					peer := req.Peer.(*tg.InputPeerChannel)
					if peer.ChannelID != id || peer.AccessHash != fresh || req.OffsetID != 350 || req.Limit != 6 {
						t.Fatalf("history did not resume its original bounded cursor: %+v", req)
					}
					if tc.rotate {
						joined.SetAccessHash(newest)
						verified.SetAccessHash(newest)
					}
					out.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{Messages: []tg.MessageClass{
						&tg.Message{ID: 349, Date: 120, PeerID: &tg.PeerChannel{ChannelID: id}, Message: "authorized page"},
					}}
				default:
					t.Fatalf("unexpected RPC %T", in)
				}
				return nil
			}))
			page, err := readAuthorizedPage(t.Context(), api, chat, Peer{ID: id, Hash: stale}, Job{Since: 100, Offset: 350, Max: 10, Seen: 4, invite: tc.invite})
			wantInvites := 0
			if tc.invite != "" {
				wantInvites = 1
			}
			if !slices.Equal(folders, tc.folders) || invites != wantInvites {
				t.Fatalf("incorrect private recovery calls: folders=%v invites=%d", folders, invites)
			}
			if tc.left || tc.revoked {
				if !errors.Is(err, ErrProtected) || history != 0 {
					t.Fatalf("unauthorized channel was read: history=%d err=%v", history, err)
				}
				return
			}
			wantHashes, wantPeer := []int64{stale, fresh, fresh}, Peer{ID: id, Hash: fresh}
			if tc.rotate {
				wantHashes = append(wantHashes, newest)
				wantPeer.Hash = newest
			}
			if err != nil || history != 1 || !slices.Equal(appliedHashes, wantHashes) || page.Peer != wantPeer || page.Offset != 349 {
				t.Fatalf("private recovery did not resume the page: peer=%+v offset=%d calls=%d verification=%v err=%v", page.Peer, page.Offset, history, appliedHashes, err)
			}
		})
	}
}
