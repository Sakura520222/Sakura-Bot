package webapi

import (
	"context"
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikibuild"
	"strings"
)

func wikiBuildModels(cfg *config.Config) wikibuild.Models {
	return func(stage string) llm.AIConfig {
		model := operatorModel(cfg)
		if stage == "review" && cfg != nil && cfg.Env != nil {
			model.Model = strings.TrimSpace(cfg.Env.Get("SAKURA_PLATFORM_WIKI_REVIEW_MODEL"))
		}
		return model
	}
}
func (s *Server) RunWikiBuilds(ctx context.Context) error {
	if s.deps.WikiBuilds == nil {
		return nil
	}
	return s.deps.WikiBuilds.Run(ctx, s.logger)
}
