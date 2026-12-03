// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

func TestHostedDeletedMemberSupergroupRemovalVerifiesRestrictionOwnership(t *testing.T) {
	const groupID, groupHash, actorID, targetID, targetHash int64 = 101, 82, 7, 9, -94
	cases := []struct {
		name   string
		change func(*tg.ChannelParticipantBanned)
		want   RemovalOutcome
	}{
		{"matching restriction", nil, RemovalRemoved},
		{"different issuer", func(b *tg.ChannelParticipantBanned) { b.KickedBy++ }, RemovalReview},
		{"different expiry", func(b *tg.ChannelParticipantBanned) { b.BannedRights.UntilDate++ }, RemovalReview},
		{"additional restriction", func(b *tg.ChannelParticipantBanned) {
			b.BannedRights.SendReactions = true
			b.BannedRights.SetFlags()
		}, RemovalReview},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			group := &tg.Channel{ID: groupID, Megagroup: true}
			group.SetAccessHash(groupHash)
			target := &tg.User{ID: targetID, Deleted: true}
			target.SetAccessHash(targetHash)
			targetPeer := &tg.PeerUser{UserID: targetID}
			inputGroup := tg.InputChannel{ChannelID: groupID, AccessHash: groupHash}
			inputTarget := tg.InputPeerUser{UserID: targetID, AccessHash: targetHash}
			var calls []string
			var rights tg.ChatBannedRights
			var cleared bool
			api := tg.NewClient(telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, out bin.Decoder) error {
				switch req := input.(type) {
				case *tg.MessagesGetDialogsRequest:
					calls = append(calls, "dialogs")
					out.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogs{
						Dialogs: []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: groupID}}},
						Chats:   []tg.ChatClass{group},
					}
				case *tg.ChannelsGetParticipantRequest:
					if got, ok := req.Channel.(*tg.InputChannel); !ok || *got != inputGroup {
						t.Fatalf("participant lookup escaped the joined group: %v", req.Channel)
					}
					result := out.(*tg.ChannelsChannelParticipant)
					if _, self := req.Participant.(*tg.InputPeerSelf); self {
						calls = append(calls, "check administrator")
						result.Participant = &tg.ChannelParticipantAdmin{UserID: actorID, AdminRights: tg.ChatAdminRights{BanUsers: true}}
						return nil
					}
					if got, ok := req.Participant.(*tg.InputPeerUser); !ok || *got != inputTarget {
						t.Fatalf("lookup escaped the selected candidate: %v", req.Participant)
					}
					switch {
					case cleared:
						calls = append(calls, "verify departure")
						result.Participant = &tg.ChannelParticipantLeft{Peer: targetPeer}
					case rights.ViewMessages:
						calls = append(calls, "read restriction")
						ban := &tg.ChannelParticipantBanned{Peer: targetPeer, Left: true, KickedBy: actorID, BannedRights: rights}
						if tc.change != nil {
							tc.change(ban)
						}
						result.Participant = ban
					default:
						calls = append(calls, "verify deleted member")
						result.Participant = &tg.ChannelParticipant{UserID: targetID}
						result.Users = []tg.UserClass{target}
					}
				case *tg.ChannelsEditBannedRequest:
					if chat, ok := req.Channel.(*tg.InputChannel); !ok || *chat != inputGroup {
						t.Fatalf("edit escaped the joined group: %v", req.Channel)
					}
					if user, ok := req.Participant.(*tg.InputPeerUser); !ok || *user != inputTarget {
						t.Fatalf("edit escaped the selected candidate: %v", req.Participant)
					}
					if rights.ViewMessages {
						if tc.change != nil || cleared || req.BannedRights != (tg.ChatBannedRights{}) {
							t.Fatalf("unexpected restriction clear: %+v", req.BannedRights)
						}
						cleared = true
						calls = append(calls, "clear restriction")
					} else {
						now := time.Now()
						until := time.Unix(int64(req.BannedRights.UntilDate), 0)
						expected := tg.ChatBannedRights{ViewMessages: true, UntilDate: req.BannedRights.UntilDate}
						expected.SetFlags()
						if req.BannedRights != expected || until.Before(now.Add(9*time.Minute)) || until.After(now.Add(11*time.Minute)) {
							t.Fatalf("edit must use a temporary view restriction: %+v", req.BannedRights)
						}
						rights = req.BannedRights
						calls = append(calls, "apply restriction")
					}
					out.(*tg.UpdatesBox).Updates = &tg.Updates{}
				default:
					t.Fatalf("unexpected RPC %T", input)
				}
				return nil
			}))
			got, err := removeCleanupSupergroupMember(context.Background(), api, groupID, actorID, targetID, targetHash)
			if err != nil || got != tc.want {
				t.Fatalf("outcome = %q, error = %v, want %q", got, err, tc.want)
			}
			wantCalls := []string{"dialogs", "check administrator", "verify deleted member", "apply restriction", "check administrator", "read restriction"}
			if tc.want == RemovalRemoved {
				wantCalls = append(wantCalls, "clear restriction", "verify departure", "check administrator")
			}
			if !slices.Equal(calls, wantCalls) {
				t.Fatalf("RPC sequence = %v, want %v", calls, wantCalls)
			}
		})
	}
}

func TestHostedDeletedMemberBasicGroupRemovalKeepsHistory(t *testing.T) {
	const groupID, actorID, targetID, targetHash int64 = 13, 7, 9, -94
	target := &tg.User{ID: targetID, Deleted: true}
	target.SetAccessHash(targetHash)
	read, removed := 0, false
	api := tg.NewClient(telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, out bin.Decoder) error {
		switch req := input.(type) {
		case *tg.MessagesGetFullChatRequest:
			read++
			if req.ChatID != groupID {
				t.Fatalf("roster lookup escaped the selected group: %v", req.ChatID)
			}
			roster := &tg.ChatParticipants{
				ChatID: groupID, Participants: []tg.ChatParticipantClass{&tg.ChatParticipantAdmin{UserID: actorID}},
			}
			if !removed {
				roster.Participants = append(roster.Participants, &tg.ChatParticipant{UserID: targetID})
			}
			*out.(*tg.MessagesChatFull) = tg.MessagesChatFull{
				FullChat: &tg.ChatFull{ID: groupID, Participants: roster},
				Chats:    []tg.ChatClass{&tg.Chat{ID: groupID}},
				Users:    []tg.UserClass{target},
			}
		case *tg.MessagesDeleteChatUserRequest:
			user, ok := req.UserID.(*tg.InputUser)
			if read != 1 || removed || req.ChatID != groupID || req.RevokeHistory ||
				!ok || user.UserID != targetID || user.AccessHash != targetHash {
				t.Fatalf("unexpected group member removal request: %+v", req)
			}
			removed = true
			out.(*tg.UpdatesBox).Updates = &tg.Updates{}
		default:
			t.Fatalf("unexpected RPC %T", input)
		}
		return nil
	}))
	got, err := removeCleanupBasicMember(context.Background(), api, groupID, actorID, targetID, 0)
	if err != nil || got != RemovalRemoved || read != 2 || !removed {
		t.Fatalf("outcome = %q, error = %v, reads = %d, removed = %t", got, err, read, removed)
	}
}
