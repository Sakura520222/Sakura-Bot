// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

// MainIndexHistoryReader exposes only the operations used by Edge index history.
type MainIndexHistoryReader interface {
	IsConnected() bool
	SelfID() int64
	GetMessages(context.Context, any, []int) ([]*mtproto.IncomingMessage, error)
}

type mainIndexHistoryPublicPeerPreparer interface {
	PreparePublicHistoryPeer(context.Context, int64, string) error
}

type mainIndexHistoryPrivateReader interface {
	GetPrivateHistoryMessages(context.Context, int64, int64, []int) ([]*mtproto.IncomingMessage, error)
}

func (s *Server) mainIndexHistoryReader() MainIndexHistoryReader {
	if s.deps.MainIndexHistory != nil {
		return s.deps.MainIndexHistory
	}
	if s.deps.BotClient != nil {
		return s.deps.BotClient
	}
	return nil
}

// verifyChannelIndexHistory accepts only candidate IDs from an authenticated
// owner device. The caller must already have verified an explicit history job
// and must recheck the returned enrollment in the transaction that imports it.
func (s *Server) verifyChannelIndexHistory(ctx context.Context, chat tenant.ManagedChat, deviceTelegramID int64, candidateIDs []int64) (channelindex.Enrollment, []knowledgearchive.Mutation, error) {
	mainBotID, valid := tg.BotIDFromToken(s.botToken())
	bot := s.mainIndexHistoryReader()
	if !valid || s.deps.DB == nil || s.deps.DB.DB == nil || bot == nil {
		return channelindex.Enrollment{}, nil, channelindex.ErrUnavailable
	}
	enrollments := channelindex.New(s.deps.DB.PlatformDB(), database.DialectMySQL)
	var verifiedUsername string
	return verifyChannelIndexHistoryPage(ctx, chat, mainBotID, deviceTelegramID, candidateIDs,
		func(ctx context.Context) (channelindex.Enrollment, error) {
			var proofUsername string
			enrollment, err := enrollments.Admit(ctx, chat, mainBotID, false, func(ctx context.Context, channel, creator int64) (channelindex.MainProof, error) {
				proof, err := s.verifyIndexMain(ctx, channel, creator)
				proofUsername = proof.PublicUsername
				return proof, err
			})
			if err == nil {
				verifiedUsername = proofUsername
			}
			return enrollment, err
		},
		func(ctx context.Context, channel int64, ids []int) ([]*mtproto.IncomingMessage, error) {
			if !bot.IsConnected() || bot.SelfID() != mainBotID {
				return nil, channelindex.ErrUnavailable
			}
			call, cancel := context.WithTimeout(ctx, 12*time.Second)
			defer cancel()
			if preparer, ok := bot.(mainIndexHistoryPublicPeerPreparer); ok && verifiedUsername != "" {
				if err := preparer.PreparePublicHistoryPeer(call, channel, verifiedUsername); err != nil {
					if errors.Is(err, mtproto.ErrPublicHistoryPeer) {
						return nil, channelindex.ErrTelegram
					}
					return nil, err
				}
				if !bot.IsConnected() || bot.SelfID() != mainBotID {
					return nil, channelindex.ErrUnavailable
				}
			}
			var messages []*mtproto.IncomingMessage
			var err error
			if private, ok := bot.(mainIndexHistoryPrivateReader); ok && verifiedUsername == "" {
				messages, err = private.GetPrivateHistoryMessages(call, mainBotID, channel, ids)
			} else {
				messages, err = bot.GetMessages(call, channel, ids)
			}
			if err == nil && (!bot.IsConnected() || bot.SelfID() != mainBotID) {
				return nil, channelindex.ErrUnavailable
			}
			return messages, err
		},
	)
}

func verifyChannelIndexHistoryPage(ctx context.Context, chat tenant.ManagedChat, mainBotID, deviceTelegramID int64, candidates []int64,
	admit func(context.Context) (channelindex.Enrollment, error),
	read func(context.Context, int64, []int) ([]*mtproto.IncomingMessage, error)) (channelindex.Enrollment, []knowledgearchive.Mutation, error) {
	var empty channelindex.Enrollment
	scope, err := tenant.RequireContext(ctx)
	if err != nil || scope.ActorID == "" || scope.TenantID != chat.TenantID || scope.CommunityID != chat.CommunityID ||
		chat.CommunityID == "" || chat.ID == "" || !chat.Enabled || chat.ChatType != tenant.ChatTypeChannel ||
		chat.TelegramChatID >= 0 || mainBotID <= 0 || deviceTelegramID <= 0 {
		return empty, nil, channelindex.ErrForbidden
	}
	if len(candidates) == 0 || len(candidates) > edgerelay.PageSize {
		return empty, nil, channelindex.ErrInvalid
	}
	ids := make([]int, 0, len(candidates))
	requested := make(map[int]bool, len(candidates))
	for _, id := range candidates {
		if id <= 0 || id > math.MaxInt32 || requested[int(id)] {
			return empty, nil, channelindex.ErrInvalid
		}
		requested[int(id)] = true
		ids = append(ids, int(id))
	}
	authorized := func(enrollment channelindex.Enrollment) bool {
		return enrollment.Enabled && enrollment.Revision > 0 && enrollment.StartedAt > 0 &&
			enrollment.TenantID == chat.TenantID && enrollment.CommunityID == chat.CommunityID &&
			enrollment.ManagedChatID == chat.ID && enrollment.TelegramChatID == chat.TelegramChatID &&
			enrollment.MainBotID == mainBotID && enrollment.CreatorUserID == scope.ActorID &&
			enrollment.CreatorTelegramID == deviceTelegramID
	}
	before, err := admit(ctx)
	if err != nil {
		return empty, nil, err
	}
	if !authorized(before) {
		return empty, nil, channelindex.ErrForbidden
	}
	messages, err := read(ctx, chat.TelegramChatID, ids)
	if err != nil {
		return empty, nil, err
	}
	now := time.Now().Add(5 * time.Minute).Unix()
	verified := make(map[int]knowledgearchive.Mutation, len(messages))
	for _, message := range messages {
		if message == nil || !requested[message.ID] || message.ChatID != chat.TelegramChatID || !message.IsBroadcast {
			return empty, nil, channelindex.ErrTelegram
		}
		// Every returned ID must match exactly one requested ID, including
		// protected or empty results that will not be imported.
		delete(requested, message.ID)
		if message.ProtectedContent || strings.TrimSpace(message.Text) == "" ||
			len(message.Text) > vectorstore.MaxTextBytes || !utf8.ValidString(message.Text) {
			continue
		}
		published := message.Date.Unix()
		changed := published
		if message.EditDate != nil {
			changed = message.EditDate.Unix()
		}
		if published <= 0 || changed < published || changed > now {
			return empty, nil, channelindex.ErrTelegram
		}
		verified[message.ID] = knowledgearchive.Mutation{
			MessageID: int64(message.ID), PublishedAt: published, ChangedAt: changed,
			Text: message.Text, ProtectionKnown: true,
		}
	}
	after, err := admit(ctx)
	if err != nil {
		return empty, nil, err
	}
	if !authorized(after) || after.Revision != before.Revision || after.StartedAt != before.StartedAt {
		return empty, nil, channelindex.ErrConflict
	}
	mutations := make([]knowledgearchive.Mutation, 0, len(verified))
	for _, id := range ids {
		if message, ok := verified[id]; ok {
			mutations = append(mutations, message)
		}
	}
	return after, mutations, nil
}
