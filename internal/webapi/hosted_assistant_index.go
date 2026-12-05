// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/channelsearch"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func OpenChannelSearch(cfg *config.Config) (*channelsearch.OpenSearch, error) {
	if cfg == nil || cfg.Env == nil {
		return nil, nil
	}
	endpoint := strings.TrimSpace(cfg.Env.Get("SAKURA_CHANNEL_INDEX_URL"))
	prefix := strings.TrimSpace(cfg.Env.Get("SAKURA_CHANNEL_INDEX_PREFIX"))
	if endpoint == "" && prefix == "" {
		return nil, nil
	}
	return channelsearch.NewOpenSearch(endpoint, prefix,
		cfg.Env.Get("SAKURA_CHANNEL_INDEX_USERNAME"), cfg.Env.Get("SAKURA_CHANNEL_INDEX_PASSWORD"))
}

// ConfigureHostedAssistantIndex binds the operator-managed index to a hosted
// Telegram worker. A tenant grant cannot choose the search endpoint or scope.
func ConfigureHostedAssistantIndex(cfg *config.Config, db *database.PlatformDB, runtime *botingress.Runtime, engine botingress.AssistantEngine, logger *slog.Logger) {
	if cfg == nil || db == nil || db.Raw() == nil || runtime == nil || engine == nil {
		return
	}
	search, err := OpenChannelSearch(cfg)
	if err == nil && search == nil {
		return
	}
	mainBotID, hasMainBot := tg.BotIDFromToken(cfg.TelegramBotToken())
	if err != nil || !hasMainBot {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("托管问答频道索引配置无效")
		return
	}
	consents := channelindex.New(db, database.DialectMySQL)
	runtime.UseAssistantIndexSearch(
		func(ctx context.Context, grant botingress.AssistantGrant, query string, limit int) ([]knowledgearchive.Source, int64, error) {
			chat, err := assistantIndexChat(ctx, grant)
			if err != nil {
				return nil, 0, err
			}
			consent, err := consents.Current(ctx, chat, mainBotID, false)
			if err != nil {
				return nil, 0, assistantIndexConsentError(err)
			}
			confirm := func() error {
				current, err := consents.Current(ctx, chat, mainBotID, false)
				if err != nil {
					return assistantIndexConsentError(err)
				}
				if current.Revision != consent.Revision || current.StartedAt != consent.StartedAt {
					return botingress.ErrAssistantGrant
				}
				return nil
			}
			if err := engine.CheckTelegramSource(ctx, chat.TelegramChatID); err != nil {
				return nil, 0, err
			}
			if err := confirm(); err != nil {
				return nil, 0, err
			}
			hits, err := search.Search(ctx, channelsearch.Scope{
				TenantID: chat.TenantID, CommunityID: chat.CommunityID, AssetID: chat.ID, Generation: consent.StartedAt,
			}, query, limit)
			if err != nil {
				return nil, 0, err
			}
			if err := confirm(); err != nil {
				return nil, 0, err
			}
			refs := make([]knowledgearchive.Source, 0, len(hits))
			for _, hit := range hits {
				refs = append(refs, knowledgearchive.Source{MessageID: hit.MessageID, Revision: hit.Revision})
			}
			return refs, consent.Revision, nil
		},
		func(ctx context.Context, tx *database.TenantTx, grant botingress.AssistantGrant, revision int64) error {
			chat, err := assistantIndexChat(ctx, grant)
			if err != nil {
				return err
			}
			return assistantIndexConsentError(consents.Gate(ctx, tx, chat, mainBotID, revision, false))
		},
	)
	if server, ok := engine.(*Server); ok {
		runtime.UseAssistantPublicSearch(func(ctx context.Context, query string, limit int) (botingress.AssistantPublicSearchResult, error) {
			posts, err := server.SearchPublicChannelPosts(ctx, query, limit)
			if err != nil {
				return botingress.AssistantPublicSearchResult{}, err
			}
			result := botingress.AssistantPublicSearchResult{Items: make([]botingress.AssistantPublicSearchHit, 0, len(posts.Items)), Partial: posts.Partial}
			for _, post := range posts.Items {
				result.Items = append(result.Items, botingress.AssistantPublicSearchHit{
					Title: post.Title, Excerpt: post.Excerpt, URL: post.URL, PublishedAt: post.PublishedAt,
				})
			}
			return result, nil
		})
	}
}

func assistantIndexChat(ctx context.Context, grant botingress.AssistantGrant) (tenant.ManagedChat, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil || tc.TenantID != grant.Tenant || tc.CommunityID != grant.Community || grant.Source == "" || grant.SourceChat >= 0 {
		return tenant.ManagedChat{}, botingress.ErrAssistantGrant
	}
	return tenant.ManagedChat{
		TenantID: grant.Tenant, CommunityID: grant.Community, ID: grant.Source,
		TelegramChatID: grant.SourceChat, ChatType: tenant.ChatTypeChannel, Enabled: true,
	}, nil
}

func assistantIndexConsentError(err error) error {
	if errors.Is(err, channelindex.ErrInactive) || errors.Is(err, channelindex.ErrConflict) || errors.Is(err, channelindex.ErrForbidden) || errors.Is(err, channelindex.ErrTelegram) {
		return botingress.ErrAssistantGrant
	}
	return err
}
