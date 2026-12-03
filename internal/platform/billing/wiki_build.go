package billing

import (
	"context"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// ResultCheckpoint stores a task output atomically with the provider usage receipt.
type ResultCheckpoint func(context.Context, *database.TenantTx, string, string) error

// WikiCallKey uses a namespace that cannot overlap free-form completion API keys.
func WikiCallKey(jobID, stage string) string { return "wikibuild:" + jobID + ":" + stage }

func (s *Service) CompleteWiki(ctx context.Context, vault *BYOKStore, platform llm.AIConfig, req CompletionRequest, jobID, asset, stage string, prepare func(context.Context) ([]llm.Message, error), save ResultCheckpoint) (*Completion, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return nil, e
	}
	if tc.CommunityID == "" || len(jobID) != 32 || asset == "" || prepare == nil || save == nil || stage != "generate" && stage != "review" {
		return nil, ErrInferenceInput
	}
	opts := completionOptions{
		exactKey:      true,
		singleAttempt: true,
		checkpoint: func(ctx context.Context, tx *database.TenantTx, id string, result Completion) error {
			return save(ctx, tx, id, result.Content)
		},
	}
	return s.complete(ctx, vault, platform, req, WikiCallKey(jobID, stage), SettleRequest{FeatureCode: "wiki_" + stage, CommunityID: tc.CommunityID, ManagedChatID: asset}, prepare, nil, nil, opts)
}
