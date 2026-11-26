package webapi

import (
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"testing"
)

// Install through the same provider editor used on deployed systems.
func setTestPurposePool(t *testing.T, cfg *config.Config, url, key string, purposes map[string]string) {
	t.Helper()
	current, e := cfg.PublicAIProviders()
	if e != nil {
		t.Fatal(e)
	}
	models := map[string]any{}
	routes := map[string]any{}
	for purpose, model := range purposes {
		models[model] = map[string]any{"name": model}
		routes[purpose] = map[string]any{"provider_id": "fixturepool", "model_id": model}
	}
	_, e = cfg.SaveAIProviders(map[string]any{
		"revision": current.Revision, "version": 2,
		"providers": map[string]any{"fixturepool": map[string]any{"name": "Configured pool", "provider": "openai", "base_url": url, "api_key": key, "models": models}},
		"routing":   routes, "vision": map[string]any{"enabled": false, "ocr": false, "description": false},
	})
	if e != nil {
		t.Fatal(e)
	}
}

func TestPurposePoolQuotesMatchSavedChannelContract(t *testing.T) {
	s, _ := openP2BillingServer(t, "saas")
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n")
	s.deps.Config = cfg
	setTestPurposePool(t, cfg, "https://model.example/v1", "test-key", map[string]string{"assistant": "chat", "summary": "digest", "wiki": "writer", "wiki_review": "critic"})
	if s.channelPlatformModel("", true).Model != "chat" || s.channelPlatformModel("", false).Model != "digest" {
		t.Fatal("wrong initial purpose quote")
	}
	for _, question := range []bool{true, false} {
		if s.channelPlatformModel("digest", question).Model != "digest" || s.channelPlatformModel("chat", question).Model != "chat" {
			t.Fatal("channel did not preserve its single approved model")
		}
	}
	if !s.smartModelReady(&distribution.SmartPolicy{Model: "digest"}) || s.smartModelReady(&distribution.SmartPolicy{Model: "chat"}) {
		t.Fatal("smart policy accepted a different purpose")
	}
	wiki := wikiBuildModels(cfg)
	if wiki("generate").Model != "writer" || wiki("review").Model != "critic" || wiki("review").APIKey != "test-key" {
		t.Fatal("independent wiki routes not used")
	}
	setTestPurposePool(t, cfg, "https://model.example/v1", "test-key", map[string]string{"assistant": "chat", "summary": "new-digest", "wiki": "writer", "wiki_review": "critic"})
	if s.channelPlatformModel("digest", true).Model != "" || s.smartModelReady(&distribution.SmartPolicy{Model: "digest"}) {
		t.Fatal("stale model silently changed")
	}
}
