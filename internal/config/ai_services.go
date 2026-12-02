// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/embedder"
	"github.com/Sakura520222/Sakura-Bot/internal/reranker"
)

type AIServiceModel struct {
	ProviderID string `json:"provider_id"`
	ModelID    string `json:"model_id"`
}

type AIDefaultModel struct {
	AIServiceModel
	SupportsVision *bool `json:"supports_vision,omitempty"`
}

type AIEmbedding struct {
	AIServiceModel
	Dimension int `json:"dimension"`
}

type AIReranking struct {
	AIServiceModel
	Endpoint string `json:"endpoint"`
	FinalK   int64  `json:"final_k"`
}

// AIServices extends the provider document with the installation's default
// chat model and the two retrieval protocols. Provider records own the keys.
type AIServices struct {
	Default   AIDefaultModel `json:"default"`
	Embedding AIEmbedding    `json:"embedding"`
	Reranking AIReranking    `json:"reranking"`
}

func parseAIServices(raw any, providers map[string]aiProvider) (*AIServices, error) {
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("ai_services: 无效的配置")
	}
	var out *AIServices
	decode := json.NewDecoder(bytes.NewReader(data))
	decode.DisallowUnknownFields()
	if err := decode.Decode(&out); err != nil || out == nil {
		return nil, fmt.Errorf("ai_services: 无效的配置")
	}
	for _, binding := range []AIServiceModel{out.Default.AIServiceModel, out.Embedding.AIServiceModel, out.Reranking.AIServiceModel} {
		if binding.ProviderID == "" && binding.ModelID == "" {
			continue
		}
		if _, ok := providers[binding.ProviderID]; !ok {
			return nil, fmt.Errorf("ai_services: 厂商不存在")
		}
		if model, err := aiString(map[string]any{"model": binding.ModelID}, "model", "ai_services", true, 256); err != nil || model != binding.ModelID {
			return nil, fmt.Errorf("ai_services: 模型 ID 无效")
		}
	}
	if out.Default.ProviderID != "" {
		if _, ok := providers[out.Default.ProviderID].models[out.Default.ModelID]; !ok {
			return nil, fmt.Errorf("ai_services.default: 模型未添加到厂商")
		}
	}
	if out.Embedding.Dimension <= 0 {
		return nil, fmt.Errorf("ai_services: 向量维度必须为正整数")
	}
	if out.Reranking.ProviderID != "" && out.Reranking.Endpoint == "" {
		return nil, fmt.Errorf("ai_services.reranking: 需要重排接口地址")
	}
	if out.Reranking.Endpoint != "" {
		if _, err := aiString(map[string]any{"endpoint": out.Reranking.Endpoint}, "endpoint", "ai_services", true, 2048); err != nil || aiHTTPURL(out.Reranking.Endpoint) != nil {
			return nil, fmt.Errorf("ai_services.reranking: 重排接口地址无效")
		}
	}
	return out, nil
}

func importAIServiceProvider(providers map[string]aiProvider, id, name, address, key string) string {
	for _, existing := range slices.Sorted(maps.Keys(providers)) {
		p := providers[existing]
		if p.baseURL == address && p.apiKey == key {
			return existing
		}
	}
	baseID := id
	for sequence := 2; ; sequence++ {
		if _, exists := providers[id]; !exists {
			break
		}
		id = baseID + "-" + strconv.Itoa(sequence)
	}
	providers[id] = aiProvider{name: name, provider: "openai", baseURL: address, apiKey: key, models: make(map[string]aiModel)}
	return id
}

func importRerankingProvider(providers map[string]aiProvider, address, key string) string {
	endpoint, err := url.Parse(address)
	if err == nil && key != "" {
		for _, id := range slices.Sorted(maps.Keys(providers)) {
			p := providers[id]
			base, err := url.Parse(p.baseURL)
			if err == nil && p.apiKey == key && base.Scheme == endpoint.Scheme && base.Host == endpoint.Host {
				return id
			}
		}
	}
	return importAIServiceProvider(providers, "reranking-service", "重排服务", address, key)
}

// UnifyAISettings moves the effective fallback from legacy settings into a
// default provider selection. Explicit purpose bindings retain their meaning.
func (c *Config) UnifyAISettings() error {
	return c.UpdateConfig(func(doc map[string]any) error {
		if _, exists := doc["ai_services"]; exists {
			return nil
		}
		original, err := parseAIProfiles(doc)
		if err != nil {
			return err
		}
		defaultSource := original
		defaultSource.routing = nil
		oldDefault := resolveEffectiveFromProfiles(defaultSource, doc, c.Env, "assistant")
		pool, err := migrateAIProvidersInternal(doc, c.Env)
		if err != nil {
			return err
		}
		limits, err := effectiveQuotaFromDoc(doc, c.Env)
		if err != nil {
			return err
		}
		services := AIServices{
			Embedding: AIEmbedding{Dimension: c.Env.EmbeddingDimension()},
			Reranking: AIReranking{
				FinalK: c.Env.GetIntDef(KeyRerankerFinal, reranker.DefaultFinalK),
			},
		}
		if oldDefault.BaseURL != "" && oldDefault.Model != "" &&
			(oldDefault.APIKey != "" || stringField(doc, "model") != "" || c.Env.Get(KeyLLMModel) != "") {
			id := importAIServiceProvider(pool.providers, "default-service", "默认推理服务", oldDefault.BaseURL, oldDefault.APIKey)
			model, exists := pool.providers[id].models[oldDefault.Model]
			if !exists {
				pool.providers[id].models[oldDefault.Model] = aiModel{}
			}
			services.Default = AIDefaultModel{AIServiceModel: AIServiceModel{ProviderID: id, ModelID: oldDefault.Model}}
			if model.supportsVision {
				vision := false
				services.Default.SupportsVision = &vision
			}
		}
		if key, address, model := c.Env.Get(KeyEmbeddingAPIKey), c.Env.Get(KeyEmbeddingAPIBase), c.Env.Get(KeyEmbeddingModel); key != "" || address != "" || model != "" {
			if address == "" {
				address = embedder.DefaultAPIBase
			}
			if model == "" {
				model = embedder.DefaultModel
			}
			id := importAIServiceProvider(pool.providers, "embedding-service", "嵌入服务", address, key)
			services.Embedding.AIServiceModel = AIServiceModel{ProviderID: id, ModelID: model}
		}
		if key, address, model := c.Env.Get(KeyRerankerAPIKey), c.Env.Get(KeyRerankerAPIBase), c.Env.Get(KeyRerankerModel); key != "" || address != "" || model != "" {
			if address == "" {
				address = reranker.DefaultAPIBase
			}
			if model == "" {
				model = reranker.DefaultModel
			}
			id := importRerankingProvider(pool.providers, address, key)
			services.Reranking.AIServiceModel = AIServiceModel{ProviderID: id, ModelID: model}
			services.Reranking.Endpoint = address
		}
		doc["ai_config_version"] = 2
		doc["ai_providers"] = dumpNormalizedProviders(pool.providers)
		doc["ai_routing"] = dumpNormalizedRoutes(pool.routing)
		doc["ai_vision"] = dumpNormalizedVision(pool.vision)
		doc["ai_services"] = services
		doc["qa_bot_quota"] = map[string]any{"user_daily_limit": limits.UserDaily, "total_daily_limit": limits.TotalDaily}
		removeLegacyAIFields(doc)
		return nil
	})
}

func removeLegacyAIFields(doc map[string]any) {
	delete(doc, "ai_profiles")
	legacy, _ := doc["ai"].(map[string]any)
	for _, key := range []string{"api_key", "base_url", "model"} {
		delete(doc, key)
		delete(legacy, key)
	}
	if legacy != nil && len(legacy) == 0 {
		delete(doc, "ai")
	}
}

// RetrievalEnvironment adapts the provider document to the existing retrieval
// clients. Each constructor reads a single snapshot of key, model and limits.
func (c *Config) RetrievalEnvironment() *Env {
	doc, err := c.readRuntime()
	if err != nil {
		return newEnvFromMap(nil)
	}
	if _, exists := doc["ai_services"]; !exists {
		return c.Env
	}
	p, err := parseAIProfiles(doc)
	if err != nil {
		return newEnvFromMap(nil)
	}
	embedding, reranking := p.services.Embedding, p.services.Reranking
	encoder := p.providers[embedding.ProviderID]
	scorer := p.providers[reranking.ProviderID]
	return newEnvFromMap(map[string]string{
		KeyEmbeddingAPIKey:    encoder.apiKey,
		KeyEmbeddingAPIBase:   encoder.baseURL,
		KeyEmbeddingModel:     embedding.ModelID,
		KeyEmbeddingDimension: strconv.Itoa(embedding.Dimension),
		KeyRerankerAPIKey:     scorer.apiKey,
		KeyRerankerAPIBase:    reranking.Endpoint,
		KeyRerankerModel:      reranking.ModelID,
		KeyRerankerFinal:      strconv.FormatInt(reranking.FinalK, 10),
	})
}
