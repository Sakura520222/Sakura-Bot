// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package billing

import (
	"context"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// TelegramPublicSearchPlanLedgerKey is shared with the Telegram receipt reader.
// The extra namespace is outside the character set for Web API request keys.
func TelegramPublicSearchPlanLedgerKey(key string) string {
	return "completion:public-search:telegram:" + key
}

// CompleteWebPublicSearchPlan preserves the Web planner's existing billing
// namespace and rechecks the payer before each provider attempt.
func (s *Service) CompleteWebPublicSearchPlan(ctx context.Context, vault *BYOKStore, platform llm.AIConfig, req CompletionRequest, key string, verify func(context.Context) error) (*Completion, error) {
	if verify == nil {
		return nil, ErrInferenceInput
	}
	return s.complete(ctx, vault, platform, req, key, SettleRequest{FeatureCode: "ai_completion"}, nil, nil, verify, completionOptions{})
}

// CompleteTelegramPublicSearchPlan checkpoints a query plan and measured usage
// together. The caller revalidates the payer before the provider receives input.
func (s *Service) CompleteTelegramPublicSearchPlan(ctx context.Context, platform llm.AIConfig, req CompletionRequest, key string, verify func(context.Context) error, checkpoint ChannelResultCheckpoint) (*Completion, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	if tc.ActorID == "" || req.CredentialID != "" || req.Model == "" || req.PriceVersion == "" || key == "" || verify == nil || checkpoint == nil {
		return nil, ErrInferenceInput
	}
	return s.complete(ctx, nil, platform, req, TelegramPublicSearchPlanLedgerKey(key),
		SettleRequest{FeatureCode: "ai_completion", CommunityID: tc.CommunityID}, nil, nil, verify,
		completionOptions{exactKey: true, checkpoint: checkpoint})
}
