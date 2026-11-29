// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package config

import (
	"slices"
	"sort"

	"github.com/Sakura520222/Sakura-Bot/internal/contracts"
)

// A legacy secondary purpose with no explicit selection inherits the primary
// purpose, including its provider. Keep that relation when migrating a v1 pool.
func inheritsNamedPurpose(routes map[string]aiRoute, purpose string) bool {
	var parent string
	switch purpose {
	case "wiki_review":
		parent = "wiki"
	case "guard":
		parent = "summary"
	case "guard_vision":
		parent = "vision"
	default:
		return false
	}
	r := routes[parent]
	return r.profileID != "" || r.model != "" || r.providerID != ""
}

// PlatformAIConfig is the connection bound in Models & Prompts. Clearing a
// binding in a saved v2 configuration must not restore an old environment key.
func (c *Config) PlatformAIConfig(purpose string) contracts.AIConf {
	if c == nil || !validAIPurpose(purpose) {
		return contracts.AIConf{}
	}
	doc, err := c.readRuntime()
	if err != nil {
		return contracts.AIConf{}
	}
	p, err := migrateAIProvidersInternal(doc, c.Env)
	if err != nil {
		return contracts.AIConf{}
	}
	resolved := resolveEffectiveFromProfiles(p, doc, c.Env, purpose)
	if resolved.ProfileID == "" {
		return contracts.AIConf{}
	}
	return resolved
}

// ConfiguredChatModel identifies a pair already set up in Models & Prompts.
type ConfiguredChatModel struct {
	ProviderID   string `json:"provider_id"`
	ProviderName string `json:"provider_name"`
	Model        string `json:"model"`
	Name         string `json:"name"`
}

func (c *Config) ConfiguredChatModels() ([]ConfiguredChatModel, error) {
	doc, err := c.readRuntime()
	if err != nil {
		return nil, err
	}
	profiles, err := migrateAIProvidersInternal(doc, c.Env)
	if err != nil {
		return nil, err
	}
	items := make([]ConfiguredChatModel, 0)
	for providerID, provider := range profiles.providers {
		for model, details := range provider.models {
			items = append(items, ConfiguredChatModel{ProviderID: providerID, ProviderName: provider.name, Model: model, Name: details.name})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.ProviderName != b.ProviderName {
			return a.ProviderName < b.ProviderName
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.ProviderID < b.ProviderID
	})
	return items, nil
}

func (c *Config) PlatformAIModel(providerID, model string) contracts.AIConf {
	if c == nil || providerID == "" || model == "" {
		return contracts.AIConf{}
	}
	doc, err := c.readRuntime()
	if err != nil {
		return contracts.AIConf{}
	}
	profiles, err := migrateAIProvidersInternal(doc, c.Env)
	if err != nil {
		return contracts.AIConf{}
	}
	provider, ok := profiles.providers[providerID]
	details, configured := provider.models[model]
	if !ok || !configured {
		return contracts.AIConf{}
	}
	return contracts.AIConf{APIKey: provider.apiKey, BaseURL: provider.baseURL, Model: model, SupportsVision: details.supportsVision}
}

// PricingModel contains only display metadata. An upstream model has one
// published retail price even if several configured providers can serve it.
type PricingModel struct {
	Model    string   `json:"model"`
	Sources  []string `json:"sources"`
	Purposes []string `json:"purposes"`
}

func (c *Config) PricingModels() ([]PricingModel, error) {
	doc, err := c.readRuntime()
	if err != nil {
		return nil, err
	}
	p, err := migrateAIProvidersInternal(doc, c.Env)
	if err != nil {
		return nil, err
	}
	entries := map[string]*PricingModel{}
	for _, provider := range p.providers {
		for model := range provider.models {
			item := entries[model]
			if item == nil {
				item = &PricingModel{Model: model, Sources: []string{}, Purposes: []string{}}
				entries[model] = item
			}
			if !slices.Contains(item.Sources, provider.name) {
				item.Sources = append(item.Sources, provider.name)
			}
		}
	}
	for _, purpose := range AIPurposes {
		bound := resolveEffectiveFromProfiles(p, doc, c.Env, purpose)
		if row := entries[bound.Model]; row != nil && bound.ProfileID != "" {
			row.Purposes = append(row.Purposes, purpose)
		}
	}
	items := make([]PricingModel, 0, len(entries))
	for _, row := range entries {
		sort.Strings(row.Sources)
		items = append(items, *row)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Model < items[j].Model })
	return items, nil
}
