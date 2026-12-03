// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"context"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// RemovalOutcome describes the observable result of one claimed candidate.
type RemovalOutcome string

const (
	RemovalRemoved RemovalOutcome = "removed"
	RemovalSkipped RemovalOutcome = "skipped"
	RemovalReview  RemovalOutcome = "review"
)

// RemoveDeletedMember revalidates and removes one candidate with the owning
// UserBot. Its guarded RPC sequence never retries a write with an unknown outcome.
func (t Telegram) RemoveDeletedMember(ctx context.Context, access Access, chat tenant.ManagedChat, target, targetHash int64) (RemovalOutcome, []byte, error) {
	if _, err := deletedMemberScope(ctx, chat); err != nil {
		return "", nil, err
	}
	if access.Expected <= 0 || access.Guard == nil || target <= 0 || target == access.Expected {
		return "", nil, ErrInput
	}
	kind, rawID := mtproto.ParseMarkedPeerID(chat.TelegramChatID)
	if rawID <= 0 || (chat.ChatType == tenant.ChatTypeGroup && kind != mtproto.PeerKindChat) ||
		(chat.ChatType == tenant.ChatTypeSupergroup && kind != mtproto.PeerKindChannel) {
		return "", nil, ErrProtected
	}

	bound, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := access.Guard(bound); err != nil {
		return "", nil, err
	}
	var outcome RemovalOutcome
	session, err := t.run(bound, access, func(call context.Context, api *tg.Client) error {
		var err error
		if kind == mtproto.PeerKindChat {
			outcome, err = removeCleanupBasicMember(call, api, rawID, access.Expected, target, targetHash)
		} else {
			outcome, err = removeCleanupSupergroupMember(call, api, rawID, access.Expected, target, targetHash)
		}
		return err
	})
	if err == nil {
		err = access.Guard(bound)
	}
	if err != nil {
		if outcome == RemovalRemoved || outcome == RemovalReview {
			return RemovalReview, nil, err
		}
		return "", nil, err
	}
	return outcome, session, nil
}

func cleanupBasicRemovalRoster(ctx context.Context, api *tg.Client, chatID, actorID int64) (*tg.ChatParticipants, []tg.UserClass, error) {
	full, err := api.MessagesGetFullChat(ctx, chatID)
	if err != nil {
		return nil, nil, err
	}
	if full == nil {
		return nil, nil, ErrCleanupRosterIncomplete
	}
	details, ok := full.FullChat.(*tg.ChatFull)
	if !ok || details == nil || details.ID != chatID {
		return nil, nil, ErrProtected
	}
	var joined bool
	for _, entity := range full.Chats {
		if group, ok := entity.(*tg.Chat); ok && group != nil && group.ID == chatID {
			joined = !group.Left && !group.Deactivated && group.MigratedTo == nil
			break
		}
	}
	roster, ok := details.Participants.(*tg.ChatParticipants)
	if !joined || !ok || roster == nil || roster.ChatID != chatID {
		return nil, nil, ErrProtected
	}
	for _, participant := range roster.Participants {
		if id, admin := mtproto.ChatParticipantActiveUserID(participant); id == actorID && admin {
			return roster, full.Users, nil
		}
	}
	return nil, nil, ErrProtected
}

func removeCleanupBasicMember(ctx context.Context, api *tg.Client, chatID, actorID, target, targetHash int64) (RemovalOutcome, error) {
	roster, users, err := cleanupBasicRemovalRoster(ctx, api, chatID, actorID)
	if err != nil {
		return "", err
	}
	var normal bool
	for _, participant := range roster.Participants {
		if id, admin := mtproto.ChatParticipantActiveUserID(participant); id == target {
			if admin {
				return RemovalSkipped, nil
			}
			normal = true
		}
	}
	if !normal {
		return RemovalSkipped, nil
	}
	user := cleanupRemovalUser(users, target)
	if user == nil {
		return RemovalReview, nil
	}
	if !user.Deleted || user.Bot {
		return RemovalSkipped, nil
	}
	if hash, ok := user.GetAccessHash(); ok && hash != 0 {
		targetHash = hash
	}
	if targetHash == 0 {
		return RemovalReview, nil
	}
	receipt, err := api.MessagesDeleteChatUser(ctx, &tg.MessagesDeleteChatUserRequest{
		ChatID: chatID, UserID: &tg.InputUser{UserID: target, AccessHash: targetHash}, RevokeHistory: false,
	})
	if err != nil {
		return RemovalReview, err
	}
	if receipt == nil {
		return RemovalReview, nil
	}
	roster, _, err = cleanupBasicRemovalRoster(ctx, api, chatID, actorID)
	if err != nil {
		return RemovalReview, err
	}
	for _, participant := range roster.Participants {
		if id, _ := mtproto.ChatParticipantActiveUserID(participant); id == target {
			return RemovalReview, nil
		}
	}
	return RemovalRemoved, nil
}

func removeCleanupSupergroupMember(ctx context.Context, api *tg.Client, chatID, actorID, target, targetHash int64) (RemovalOutcome, error) {
	channel, err := joinedCleanupSupergroup(ctx, api, chatID)
	if err != nil {
		return "", err
	}
	if err := verifyCleanupSupergroupRemovalRights(ctx, api, channel, actorID); err != nil {
		return "", err
	}
	if targetHash == 0 {
		targetHash, err = cleanupRemovalAccessHash(ctx, api, channel, target)
		if err != nil {
			return "", err
		}
		if targetHash == 0 {
			return RemovalReview, nil
		}
		if err := verifyCleanupSupergroupRemovalRights(ctx, api, channel, actorID); err != nil {
			return "", err
		}
	}

	request := &tg.ChannelsGetParticipantRequest{
		Channel: channel, Participant: &tg.InputPeerUser{UserID: target, AccessHash: targetHash},
	}
	member, err := api.ChannelsGetParticipant(ctx, request)
	if tgerr.Is(err, "USER_NOT_PARTICIPANT") {
		if err := verifyCleanupSupergroupRemovalRights(ctx, api, channel, actorID); err != nil {
			return "", err
		}
		return RemovalSkipped, nil
	}
	if err != nil {
		return "", err
	}
	if member == nil {
		return RemovalReview, nil
	}
	normal, ok := member.Participant.(*tg.ChannelParticipant)
	if !ok || normal == nil {
		if cleanupRemovalParticipantID(member.Participant) == target {
			return RemovalSkipped, nil
		}
		return RemovalReview, nil
	}
	if normal.UserID != target {
		return RemovalReview, nil
	}
	user := cleanupRemovalUser(member.Users, target)
	if user == nil {
		return RemovalReview, nil
	}
	if !user.Deleted || user.Bot {
		return RemovalSkipped, nil
	}
	if hash, ok := user.GetAccessHash(); ok && hash != 0 {
		request.Participant = &tg.InputPeerUser{UserID: target, AccessHash: hash}
	}

	// A temporary restriction expires even when a reply or the lease is lost.
	rights, err := mtproto.BannedRightsToTG(mtproto.BannedRights{
		ViewMessages: true, UntilDate: time.Now().Add(10 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	rights.SetFlags()
	edit := &tg.ChannelsEditBannedRequest{Channel: channel, Participant: request.Participant, BannedRights: rights}
	receipt, err := api.ChannelsEditBanned(ctx, edit)
	if err != nil {
		return RemovalReview, err
	}
	if receipt == nil {
		return RemovalReview, nil
	}
	if err := verifyCleanupSupergroupRemovalRights(ctx, api, channel, actorID); err != nil {
		return RemovalReview, err
	}
	member, err = api.ChannelsGetParticipant(ctx, request)
	if err != nil {
		return RemovalReview, err
	}
	if member == nil {
		return RemovalReview, nil
	}
	ban, ok := member.Participant.(*tg.ChannelParticipantBanned)
	if !ok || ban == nil || !ban.Left || cleanupRemovalPeerID(ban.Peer) != target ||
		ban.KickedBy != actorID || ban.BannedRights != rights {
		return RemovalReview, nil
	}
	edit.BannedRights = tg.ChatBannedRights{}
	receipt, err = api.ChannelsEditBanned(ctx, edit)
	if err != nil {
		return RemovalReview, err
	}
	if receipt == nil {
		return RemovalReview, nil
	}
	member, err = api.ChannelsGetParticipant(ctx, request)
	if !tgerr.Is(err, "USER_NOT_PARTICIPANT") {
		if err != nil {
			return RemovalReview, err
		}
		if member == nil {
			return RemovalReview, nil
		}
		left, ok := member.Participant.(*tg.ChannelParticipantLeft)
		if !ok || left == nil || cleanupRemovalPeerID(left.Peer) != target {
			return RemovalReview, nil
		}
	}
	if err := verifyCleanupSupergroupRemovalRights(ctx, api, channel, actorID); err != nil {
		return RemovalReview, err
	}
	return RemovalRemoved, nil
}

func verifyCleanupSupergroupRemovalRights(ctx context.Context, api *tg.Client, channel *tg.InputChannel, actorID int64) error {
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
			if participant != nil && participant.UserID == actorID && participant.AdminRights.BanUsers {
				return nil
			}
		}
	}
	return ErrProtected
}

func cleanupRemovalUser(users []tg.UserClass, target int64) *tg.User {
	for _, entity := range users {
		if user, ok := entity.(*tg.User); ok && user != nil && user.ID == target && !user.Min {
			return user
		}
	}
	return nil
}

func cleanupRemovalPeerID(peer tg.PeerClass) int64 {
	if user, ok := peer.(*tg.PeerUser); ok && user != nil {
		return user.UserID
	}
	return 0
}

func cleanupRemovalParticipantID(participant tg.ChannelParticipantClass) int64 {
	switch member := participant.(type) {
	case *tg.ChannelParticipantBanned:
		if member != nil {
			return cleanupRemovalPeerID(member.Peer)
		}
	case *tg.ChannelParticipantLeft:
		if member != nil {
			return cleanupRemovalPeerID(member.Peer)
		}
	default:
		return mtproto.ChannelParticipantActiveUserID(participant)
	}
	return 0
}

func cleanupRemovalAccessHash(ctx context.Context, api *tg.Client, channel *tg.InputChannel, target int64) (int64, error) {
	// Older scans have no peer hash. Bound that read to four roster pages.
	for offset, page := 0, 0; page < 4; page++ {
		response, err := api.ChannelsGetParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
			Channel: channel, Filter: &tg.ChannelParticipantsSearch{}, Offset: offset, Limit: cleanupRosterPageSize,
		})
		if err != nil {
			return 0, err
		}
		roster, ok := response.(*tg.ChannelsChannelParticipants)
		if !ok || roster == nil {
			return 0, ErrCleanupRosterIncomplete
		}
		seen := len(roster.Participants)
		if seen > cleanupRosterPageSize || offset+seen > roster.Count || (seen == 0 && offset < roster.Count) {
			return 0, ErrCleanupRosterIncomplete
		}
		for _, participant := range roster.Participants {
			if cleanupRemovalParticipantID(participant) != target {
				continue
			}
			if user := cleanupRemovalUser(roster.Users, target); user != nil {
				if hash, ok := user.GetAccessHash(); ok && hash != 0 {
					return hash, nil
				}
			}
			return 0, nil
		}
		offset += seen
		if offset == roster.Count {
			break
		}
	}
	return 0, nil
}
