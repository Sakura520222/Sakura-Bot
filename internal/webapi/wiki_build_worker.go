package webapi

import (
	"context"
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikibuild"
)

func wikiBuildModels(cfg *config.Config) wikibuild.Models {
	return func(stage string) llm.AIConfig {
		if stage == "review" {
			return operatorModel(cfg, "wiki_review")
		}
		return operatorModel(cfg, "wiki")
	}
}
func (s *Server) RunWikiBuilds(ctx context.Context) error {
	if s.deps.WikiBuilds == nil {
		return nil
	}
	return s.deps.WikiBuilds.Run(ctx, s.logger)
}
