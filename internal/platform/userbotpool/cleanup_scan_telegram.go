// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
)

const (
	cleanupRosterPageSize   = 200
	cleanupMaxRosterOffset  = 1<<31 - 1 - cleanupRosterPageSize
	cleanupDialogsPerFolder = 1000
)

// ErrCleanupRosterIncomplete indicates that Telegram could not prove the requested page.
var ErrCleanupRosterIncomplete = errors.New("Telegram group roster page is incomplete")

// CleanupScanPage contains the deleted members found in a verified roster page.
type CleanupScanPage struct {
	Seen                int
	NextOffset          int
	Done                bool
	DeletedIDs          []int64
	DeletedAccessHashes map[int64]int64
}

// ScanDeletedMembers reads one page from an enabled managed group using its leased UserBot session.
func (t Telegram) ScanDeletedMembers(ctx context.Context, access Access, chat tenant.ManagedChat, offset int) (CleanupScanPage, []byte, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return CleanupScanPage{}, nil, err
	}
	if !chat.Enabled || chat.ID == "" || chat.CommunityID == "" || chat.TenantID != tc.TenantID ||
		(tc.CommunityID != "" && chat.CommunityID != tc.CommunityID) {
		return CleanupScanPage{}, nil, ErrProtected
	}
	if access.Expected <= 0 || access.Guard == nil || offset < 0 || offset > cleanupMaxRosterOffset {
		return CleanupScanPage{}, nil, ErrInput
	}
	kind, rawID := mtproto.ParseMarkedPeerID(chat.TelegramChatID)
	switch chat.ChatType {
	case tenant.ChatTypeGroup:
		if kind != mtproto.PeerKindChat || rawID <= 0 {
			return CleanupScanPage{}, nil, ErrProtected
		}
	case tenant.ChatTypeSupergroup:
		if kind != mtproto.PeerKindChannel || rawID <= 0 {
			return CleanupScanPage{}, nil, ErrProtected
		}
	default:
		return CleanupScanPage{}, nil, ErrProtected
	}

	bound, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := access.Guard(bound); err != nil {
		return CleanupScanPage{}, nil, err
	}
	var page CleanupScanPage
	session, err := t.run(bound, access, func(call context.Context, api *tg.Client) error {
		var err error
		if kind == mtproto.PeerKindChat {
			page, err = readCleanupBasicGroup(call, api, rawID, access.Expected, offset)
		} else {
			page, err = readCleanupSupergroup(call, api, rawID, access.Expected, offset)
		}
		return err
	})
	if err != nil {
		return CleanupScanPage{}, nil, err
	}
	if err := access.Guard(bound); err != nil {
		return CleanupScanPage{}, nil, err
	}
	return page, session, nil
}

func readCleanupBasicGroup(ctx context.Context, api *tg.Client, chatID, actorID int64, offset int) (CleanupScanPage, error) {
	full, err := api.MessagesGetFullChat(ctx, chatID)
	if err != nil {
		return CleanupScanPage{}, err
	}
	if full == nil {
		return CleanupScanPage{}, ErrCleanupRosterIncomplete
	}
	details, ok := full.FullChat.(*tg.ChatFull)
	if !ok || details == nil || details.ID != chatID {
		return CleanupScanPage{}, ErrProtected
	}
	var joined bool
	for _, entity := range full.Chats {
		if chat, ok := entity.(*tg.Chat); ok && chat != nil && chat.ID == chatID {
			joined = !chat.Left && !chat.Deactivated && chat.MigratedTo == nil
			break
		}
	}
	if !joined {
		return CleanupScanPage{}, ErrProtected
	}
	roster, ok := details.Participants.(*tg.ChatParticipants)
	if !ok || roster == nil || roster.ChatID != chatID {
		return CleanupScanPage{}, ErrProtected
	}
	var administrator bool
	for _, participant := range roster.Participants {
		id, admin := mtproto.ChatParticipantActiveUserID(participant)
		if id == actorID && admin {
			administrator = true
			break
		}
	}
	if !administrator {
		return CleanupScanPage{}, ErrProtected
	}
	if offset > len(roster.Participants) {
		return CleanupScanPage{}, ErrCleanupRosterIncomplete
	}
	next := min(len(roster.Participants), offset+cleanupRosterPageSize)
	active := make(map[int64]struct{}, next-offset)
	for _, participant := range roster.Participants[offset:next] {
		if id, _ := mtproto.ChatParticipantActiveUserID(participant); id > 0 {
			active[id] = struct{}{}
		}
	}
	ids, hashes := cleanupDeletedUserRefs(full.Users, active, actorID)
	return CleanupScanPage{Seen: next - offset, NextOffset: next, Done: next == len(roster.Participants),
		DeletedIDs: ids, DeletedAccessHashes: hashes}, nil
}

func readCleanupSupergroup(ctx context.Context, api *tg.Client, chatID, actorID int64, offset int) (CleanupScanPage, error) {
	channel, err := joinedCleanupSupergroup(ctx, api, chatID)
	if err != nil {
		return CleanupScanPage{}, err
	}
	if err := verifyCleanupSupergroupAdmin(ctx, api, channel, actorID); err != nil {
		return CleanupScanPage{}, err
	}
	result, err := api.ChannelsGetParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
		Channel: channel,
		Filter:  &tg.ChannelParticipantsSearch{},
		Offset:  offset,
		Limit:   cleanupRosterPageSize,
	})
	if err != nil {
		return CleanupScanPage{}, err
	}
	roster, ok := result.(*tg.ChannelsChannelParticipants)
	if !ok || roster == nil {
		return CleanupScanPage{}, ErrCleanupRosterIncomplete
	}
	seen := len(roster.Participants)
	next := offset + seen
	if seen > cleanupRosterPageSize || next > roster.Count || (seen == 0 && next < roster.Count) {
		return CleanupScanPage{}, ErrCleanupRosterIncomplete
	}
	if err := verifyCleanupSupergroupAdmin(ctx, api, channel, actorID); err != nil {
		return CleanupScanPage{}, err
	}
	active := make(map[int64]struct{}, seen)
	for _, participant := range roster.Participants {
		if id := mtproto.ChannelParticipantActiveUserID(participant); id > 0 {
			active[id] = struct{}{}
		}
	}
	ids, hashes := cleanupDeletedUserRefs(roster.Users, active, actorID)
	return CleanupScanPage{Seen: seen, NextOffset: next, Done: next == roster.Count,
		DeletedIDs: ids, DeletedAccessHashes: hashes}, nil
}

func joinedCleanupSupergroup(ctx context.Context, api *tg.Client, chatID int64) (*tg.InputChannel, error) {
	// The main and archive dialogs are both read from the leased account.
	for _, folder := range []int{0, 1} {
		iter := dialogs.NewQueryBuilder(api).GetDialogs().FolderID(folder).Iter()
		for i := 0; i < cleanupDialogsPerFolder && iter.Next(ctx); i++ {
			entry := iter.Value()
			dialogue, ok := entry.Dialog.(*tg.Dialog)
			if !ok || dialogue == nil {
				continue
			}
			peer, ok := dialogue.Peer.(*tg.PeerChannel)
			if !ok || peer == nil || peer.ChannelID != chatID {
				continue
			}
			channel, ok := entry.Entities.Channel(chatID)
			if !ok || channel == nil || channel.ID != chatID || channel.Min || channel.Left ||
				channel.Broadcast || !channel.Megagroup {
				return nil, ErrProtected
			}
			hash, ok := channel.GetAccessHash()
			if !ok || hash == 0 {
				return nil, ErrProtected
			}
			return &tg.InputChannel{ChannelID: chatID, AccessHash: hash}, nil
		}
		if err := iter.Err(); err != nil {
			return nil, err
		}
	}
	return nil, ErrProtected
}

func verifyCleanupSupergroupAdmin(ctx context.Context, api *tg.Client, channel *tg.InputChannel, actorID int64) error {
	member, err := api.ChannelsGetParticipant(ctx, &tg.ChannelsGetParticipantRequest{
		Channel: channel, Participant: &tg.InputPeerSelf{},
	})
	if err != nil {
		return err
	}
	if member != nil {
		switch participant := member.Participant.(type) {
		case *tg.ChannelParticipantCreator:
			if participant != nil && participant.UserID == actorID {
				return nil
			}
		case *tg.ChannelParticipantAdmin:
			if participant != nil && participant.UserID == actorID {
				return nil
			}
		}
	}
	return ErrProtected
}

func cleanupDeletedUserRefs(users []tg.UserClass, active map[int64]struct{}, actorID int64) ([]int64, map[int64]int64) {
	var ids []int64
	hashes := make(map[int64]int64)
	for _, entry := range users {
		user, ok := entry.(*tg.User)
		if !ok || user == nil || !user.Deleted || user.ID == actorID {
			continue
		}
		if _, current := active[user.ID]; current {
			ids = append(ids, user.ID)
			if hash, present := user.GetAccessHash(); !user.Min && present && hash != 0 {
				hashes[user.ID] = hash
			}
			delete(active, user.ID)
		}
	}
	slices.Sort(ids)
	return ids, hashes
}
