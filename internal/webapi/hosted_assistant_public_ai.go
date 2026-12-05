// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
)

func ConfigureHostedAssistantPublicAI(runtime *botingress.Runtime, engine botingress.AssistantEngine) {
	if server, ok := engine.(*Server); runtime != nil && ok && server != nil && server.billingSvc != nil && server.telegramPublicAISearchConfigured() {
		runtime.UseAssistantPublicAIPlanner(server.planTelegramPublicAISearch, server.searchTelegramPublicAI)
	}
}

func (s *Server) telegramPublicAISearchConfigured() bool {
	available := s.publicAISources()
	// The hosted Wiki reader can finish starting after Bot registration.
	// Actual readiness still governs every paid request below.
	return available.channels || s.domainOrigin() != nil && (s.deps.WikiReader != nil || available.contributions)
}

func (s *Server) planTelegramPublicAISearch(ctx context.Context, rawQuery, key string, authorize func(context.Context) error, checkpoint botingress.AssistantPublicAIPlanCheckpoint) error {
	if !canPayForTelegramPublicAI(ctx) || authorize == nil {
		return botingress.ErrAssistantGrant
	}
	rawQuery = strings.TrimSpace(rawQuery)
	if rawQuery == "" || utf8.RuneCountInString(rawQuery) > 512 || checkpoint == nil {
		return billing.ErrInferenceInput
	}
	available := s.publicAISources()
	if !available.channels && (s.domainOrigin() == nil || !available.news && !available.contributions) {
		return billing.ErrInferenceConfig
	}
	platform := s.platformModel("assistant")
	if platform.Model == "" || platform.BaseURL == "" || platform.APIKey == "" {
		return billing.ErrInferenceConfig
	}
	price, err := s.billingSvc.ActiveModelPrice(ctx, "platform", platform.Model)
	if err != nil {
		return err
	}
	_, err = s.billingSvc.CompleteTelegramPublicSearchPlan(ctx, platform, billing.CompletionRequest{
		Prompt: publicAISearchPrompt(rawQuery), Model: platform.Model, PriceVersion: price.PriceVersion,
	}, key, authorize, func(ctx context.Context, tx *database.TenantTx, callID string, completion billing.Completion) error {
		// A paid call with invalid output also needs a terminal checkpoint.
		query, _ := parsePublicAISearchPlan(completion.Content)
		return checkpoint(ctx, tx, callID, query)
	})
	return err
}

func canPayForTelegramPublicAI(ctx context.Context) bool {
	scope, err := tenant.RequireContext(ctx)
	if err != nil || scope.ActorID == "" {
		return false
	}
	return rbac.Authorize(rbac.Subject{Authenticated: true, UserID: scope.ActorID, TenantID: scope.TenantID, Roles: scope.Roles},
		rbac.PermBYOKManage, rbac.Resource{TenantID: scope.TenantID}) == nil
}

func (s *Server) searchTelegramPublicAI(ctx context.Context, query string, limit int) (botingress.AssistantPublicAISearchResult, error) {
	if !canPayForTelegramPublicAI(ctx) {
		return botingress.AssistantPublicAISearchResult{}, botingress.ErrAssistantGrant
	}
	if limit < 1 || limit > 20 || !validPublicAISearchPlan(query) {
		return botingress.AssistantPublicAISearchResult{}, billing.ErrInferenceInput
	}
	available := s.publicAISources()
	origin := s.domainOrigin()
	partial := origin == nil && (available.news || available.contributions)
	if origin == nil {
		available.news, available.contributions = false, false
	}
	if !available.any() {
		return botingress.AssistantPublicAISearchResult{}, errPublicChannelDown
	}
	data := s.readPublicAISources(ctx, available, query, limit)
	if data.ChannelPosts.Status == "unavailable" && data.News.Status == "unavailable" && data.Contributions.Status == "unavailable" {
		return botingress.AssistantPublicAISearchResult{}, errPublicChannelDown
	}
	result := botingress.AssistantPublicAISearchResult{
		Items: make([]botingress.AssistantPublicAIHit, 0, limit),
		Partial: partial || available.channels && data.ChannelPosts.Status != "ok" ||
			available.news && data.News.Status != "ok" || available.contributions && data.Contributions.Status != "ok",
	}
	count := max(len(data.ChannelPosts.Items), len(data.News.Items), len(data.Contributions.Items))
	for i := 0; i < count && len(result.Items) < limit; i++ {
		if i < len(data.ChannelPosts.Items) {
			post := data.ChannelPosts.Items[i]
			result.Items = append(result.Items, botingress.AssistantPublicAIHit{Kind: "channel_post", Title: post.Title, Excerpt: post.Excerpt, URL: post.URL})
		}
		if i < len(data.News.Items) && len(result.Items) < limit {
			article := data.News.Items[i]
			link := *origin
			link.Path = article.URL
			result.Items = append(result.Items, botingress.AssistantPublicAIHit{Kind: "news", Title: article.Title, Excerpt: article.Excerpt, URL: link.String()})
		}
		if i < len(data.Contributions.Items) && len(result.Items) < limit {
			article := data.Contributions.Items[i]
			link := *origin
			link.Path = article.URL
			result.Items = append(result.Items, botingress.AssistantPublicAIHit{Kind: "contribution", Title: article.Title, URL: link.String()})
		}
	}
	return result, nil
}
