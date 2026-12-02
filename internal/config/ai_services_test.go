// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/contracts"
	"github.com/Sakura520222/Sakura-Bot/internal/embedder"
	"github.com/Sakura520222/Sakura-Bot/internal/reranker"
)

func TestUnifyAISettingsPreservesOriginalAndBoundConnections(t *testing.T) {
	const source = `{
	  "api_key":"original-key", "base_url":"http://model-gateway:3000/v1", "model":"original-default",
	  "ai_config_version":2,
	  "ai_profiles":{"old":{"name":"Old","base_url":"https://unused.example.org/v1","model":"retired","api_key":"unused-fixture"}},
	  "ai_providers":{"selected":{"name":"Selected","base_url":"https://model.example.org/v1","api_key":"selected-key","models":{"vision":{"supports_vision":true}}}},
	  "ai_routing":{"assistant":{"provider_id":"selected","model_id":"vision","reasoning_effort":"high"}},
	  "qa_bot_quota":{"user_daily_limit":8}
	}`
	env := map[string]string{
		KeyLLMAPIKey: "environment-key", KeyDeepseekAPIKey: "obsolete-alias", KeyLLMModel: "environment-model",
		KeyEmbeddingAPIKey: "retrieval-key", KeyEmbeddingAPIBase: "https://retrieval.example.org/v1",
		KeyEmbeddingModel: "embed-fixture", KeyEmbeddingDimension: "1536",
		KeyRerankerAPIKey: "retrieval-key", KeyRerankerAPIBase: "https://retrieval.example.org/v1/rerank",
		KeyRerankerModel: "rank-fixture", KeyRerankerTopK: "31", KeyRerankerFinal: "6",
		KeyQABotUserLimit: "5", KeyQABotDailyLimit: "300",
	}
	cfg := newTestConfig(t, env, source, "")
	if err := cfg.Init(); err != nil {
		t.Fatal(err)
	}
	byPurpose, platform := map[string]contracts.AIConf{}, map[string]contracts.AIConf{}
	for _, purpose := range AIPurposes {
		byPurpose[purpose], platform[purpose] = cfg.EffectiveAIConfig(purpose), cfg.PlatformAIConfig(purpose)
	}
	embedding := embedder.NewGenerator(cfg.Env).Config()
	ranking := reranker.New(cfg.Env).Config()
	// The old candidate hint was never used by Rerank.
	ranking.TopK = reranker.DefaultTopK
	quota, err := cfg.EffectiveQuota()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.UnifyAISettings(); err != nil {
		t.Fatal(err)
	}
	cfg.Env = newEnvFromMap(map[string]string{KeyDeepseekAPIKey: "stale-credential", KeyEmbeddingDimension: "2222"})
	for _, purpose := range AIPurposes {
		if cfg.EffectiveAIConfig(purpose) != byPurpose[purpose] || cfg.PlatformAIConfig(purpose) != platform[purpose] {
			t.Fatalf("effective configuration changed for %s", purpose)
		}
	}
	if embedder.NewGenerator(cfg.RetrievalEnvironment()).Config() != embedding || reranker.New(cfg.RetrievalEnvironment()).Config() != ranking {
		t.Fatal("retrieval service parameters changed")
	}
	if limit, err := cfg.EffectiveQuota(); err != nil || quota != limit {
		t.Fatalf("quota changed during import: %+v (%v)", limit, err)
	}
	view, err := cfg.PublicAIProviders()
	if err != nil || view.Services == nil || view.Services.Default.ModelID != "original-default" ||
		view.Services.Embedding.ProviderID != view.Services.Reranking.ProviderID || len(view.Providers) != 3 {
		t.Fatalf("provider migration did not reuse the retrieval credential: %v", err)
	}
	body, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"original-key", "selected-key", "retrieval-key"} {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatal("the provider response exposed a credential")
		}
	}
	for _, key := range []string{"api_key", "base_url", "model", "ai_profiles"} {
		if _, found := cfg.RawSnapshot()[key]; found {
			t.Fatalf("legacy field retained in the active document: %s", key)
		}
	}
	before, err := os.ReadFile(cfg.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.UnifyAISettings(); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(cfg.ConfigPath()); err != nil || !bytes.Equal(before, after) {
		t.Fatal("repeat migration rewrote the unified document")
	}
	parsed, err := parseAIProfiles(cfg.RawSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	providers := dumpNormalizedProviders(parsed.providers)
	for _, entry := range providers {
		delete(entry.(map[string]any), "api_key")
	}
	input := map[string]any{"version": 2, "providers": providers, "routing": dumpNormalizedRoutes(parsed.routing),
		"vision": dumpNormalizedVision(parsed.vision), "revision": view.Revision}
	if _, err := cfg.SaveAIProviders(input); err != nil {
		t.Fatal(err)
	}
	if cfg.EffectiveAIConfig("summary").APIKey != "original-key" {
		t.Fatal("an older provider client removed the unified default or its credential")
	}
	delete(providers, view.Services.Embedding.ProviderID)
	if _, err := cfg.SaveAIProviders(input); !errors.Is(err, ErrConfigValidation) {
		t.Fatal("a provider still used for retrieval was removed")
	}
}

func TestUnifyDeepseekAliasIntoDefaultModel(t *testing.T) {
	cfg := newTestConfig(t, map[string]string{KeyDeepseekAPIKey: "legacy-only-key"}, `{"ai_config_version":2}`, "")
	if err := cfg.Init(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.UnifyAISettings(); err != nil {
		t.Fatal(err)
	}
	cfg.Env = newEnvFromMap(nil)
	if got := cfg.EffectiveAIConfig(); got.APIKey != "legacy-only-key" || got.Model != defaultLLMModel || cfg.PlatformAIConfig("assistant").APIKey != "" {
		t.Fatal("the one-time alias import changed the default or enabled a platform route")
	}
}
