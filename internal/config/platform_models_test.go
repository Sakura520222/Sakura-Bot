// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPlatformPricesUseModelPool(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	doc := filepath.Join(dir, "config.json")
	if err := os.WriteFile(env, []byte("SAKURA_PLATFORM_AI_BASE_URL=https://old.example/v1\nSAKURA_PLATFORM_AI_API_KEY=oldsecret\nSAKURA_PLATFORM_AI_MODEL=legacy-chat\nSAKURA_PLATFORM_WIKI_REVIEW_MODEL=legacy-review\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(doc, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := New(env, doc)
	if err := cfg.Init(); err != nil {
		t.Fatal(err)
	}
	v, err := cfg.PublicAIProviders()
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Providers) != 1 || v.Effective["assistant"].ModelID != "legacy-chat" || v.Effective["wiki_review"].ModelID != "legacy-review" || cfg.PlatformAIConfig("wiki_review").APIKey != "oldsecret" {
		t.Fatal("older installation lost its platform route")
	}
	provider := func(name, key string, models map[string]any) map[string]any {
		return map[string]any{"name": name, "provider": "openai", "base_url": "https://" + name + ".example/v1", "api_key": key, "models": models}
	}
	providers := map[string]any{"alpha": provider("Alpha", "first-secret", map[string]any{"same": map[string]any{}, "unused": map[string]any{}}), "beta": provider("Beta", "second-secret", map[string]any{"same": map[string]any{}, "review": map[string]any{}})}
	routing := map[string]any{"assistant": map[string]any{"provider_id": "beta", "model_id": "same"}, "summary": map[string]any{"provider_id": "alpha", "model_id": "same"}, "wiki": map[string]any{"provider_id": "beta", "model_id": "review"}}
	_, err = cfg.SaveAIProviders(map[string]any{"version": 2, "vision": map[string]any{}, "revision": v.Revision, "providers": providers, "routing": routing})
	if err != nil {
		t.Fatal(err)
	}
	items, err := cfg.PricingModels()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[1].Model != "same" || !reflect.DeepEqual(items[1].Sources, []string{"Alpha", "Beta"}) || items[2].Model != "unused" {
		t.Fatal("wrong catalog", items)
	}
	for purpose, key := range map[string]string{"assistant": "second-secret", "summary": "first-secret", "wiki_review": "second-secret"} {
		if got := cfg.PlatformAIConfig(purpose); got.APIKey != key || got.Model != cfg.EffectiveAIConfig(purpose).Model {
			t.Fatal("wrong binding", purpose)
		}
	}
	if cfg.PlatformAIConfig("vision").Model != "" {
		t.Fatal("stale environment resurrected unbound purpose")
	}
	raw, _ := json.Marshal(items)
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "https://") || strings.Contains(string(raw), "legacy-") {
		t.Fatal("credential or stale environment in catalog")
	}
}
