// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

const promptTemplatesKey = "prompt_templates"

var promptTypes = [...]PromptType{PromptSummary, PromptPoll, PromptQA}

func (c *Config) usesSharedPrompts() bool {
	return c.IsSaaSMode() && c.shared.Load() != nil
}

func promptTemplates(doc map[string]any) map[string]any {
	templates, _ := doc[promptTemplatesKey].(map[string]any)
	return templates
}

func promptWithDefault(kind PromptType, value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" || value == strings.TrimSpace(fallback) {
		return fallback
	}
	if kind == PromptSummary {
		normalized := strings.ReplaceAll(value, "\r\n", "\n")
		if normalized == strings.TrimSpace(summaryPromptBase) || normalized == legacyDefaultSummaryPrompt {
			return fallback
		}
	}
	if kind == PromptQA {
		return migratePersona(value)
	}
	return value
}

func sharedPrompt(doc map[string]any, kind PromptType, fallback string) string {
	raw, _ := promptTemplates(doc)[string(kind)].(string)
	return promptWithDefault(kind, raw, fallback)
}

func setPromptTemplate(doc map[string]any, kind PromptType, content string) {
	templates := promptTemplates(doc)
	if templates == nil {
		templates = make(map[string]any)
		doc[promptTemplatesKey] = templates
	}
	templates[string(kind)] = content
}

func (c *Config) legacyPromptForImport(kind PromptType, doc map[string]any) (string, error) {
	if kind == PromptQA {
		if persona := stringField(doc, "qa_bot_persona"); persona != "" {
			return persona, nil
		}
		if persona, ok := c.personaFromEnv(); ok {
			return persona, nil
		}
	}
	path, err := c.PromptFilePath(kind)
	if err != nil {
		return "", err
	}
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot import legacy %s prompt: %w", kind, err)
	}
	return string(content), nil
}

// Import once per prompt. A replica without a legacy file cannot erase an
// existing override or prevent a later replica from importing its source.
func (c *Config) importLegacyPrompts(ctx context.Context, repo DocumentRepository, current VersionedDocument, doc map[string]any) (VersionedDocument, error) {
	if !c.IsSaaSMode() {
		return current, nil
	}
	seeds := make(map[PromptType]string)
	for _, kind := range promptTypes {
		if _, exists := promptTemplates(doc)[string(kind)]; exists {
			continue
		}
		legacy, err := c.legacyPromptForImport(kind, doc)
		if err != nil {
			return VersionedDocument{}, err
		}
		fallback, _ := DefaultPrompt(kind)
		if promptWithDefault(kind, legacy, fallback) != fallback {
			seeds[kind] = legacy
		}
	}
	if len(seeds) == 0 {
		return current, nil
	}
	return repo.Change(ctx, func(raw []byte) ([]byte, bool, error) {
		latest, err := decodeDocument(raw)
		if err != nil {
			return nil, false, err
		}
		changed := false
		for kind, seed := range seeds {
			if _, exists := promptTemplates(latest)[string(kind)]; !exists {
				setPromptTemplate(latest, kind, seed)
				changed = true
			}
		}
		if !changed {
			return raw, false, nil
		}
		_, encoded, err := normalizeAndValidateConfig(latest)
		return encoded, true, err
	})
}

func (c *Config) publishDocumentEvent(ctx context.Context, event ConfigChangedEvent) {
	c.EventBus().Publish(ctx, event)
	if !c.IsSaaSMode() || !event.HasChanged(promptTemplatesKey) {
		return
	}
	for _, kind := range promptTypes {
		fallback, _ := DefaultPrompt(kind)
		content := sharedPrompt(event.Config, kind, fallback)
		if content == sharedPrompt(event.OldConfig, kind, fallback) {
			continue
		}
		c.setLastPrompt(kind, content)
		c.EventBus().PublishPrompt(ctx, PromptChangedEvent{PromptType: kind, Content: content, Timestamp: event.Timestamp})
	}
}

// LegacyPromptExport materializes database-backed prompts for an older binary.
// The copy of the old persona field lets the export override legacy env defaults.
func LegacyPromptExport(runtime []byte) ([]byte, map[string][]byte, error) {
	doc, err := decodeDocument(runtime)
	if err != nil {
		return nil, nil, err
	}
	files := make(map[string][]byte)
	for _, kind := range promptTypes {
		if _, exists := promptTemplates(doc)[string(kind)]; !exists {
			continue
		}
		name, err := promptFileName(kind)
		if err != nil {
			return nil, nil, err
		}
		fallback, _ := DefaultPrompt(kind)
		content := sharedPrompt(doc, kind, fallback)
		files[name] = []byte(content)
		if kind == PromptQA {
			doc["qa_bot_persona"] = content
		}
	}
	if len(files) == 0 {
		return runtime, nil, nil
	}
	_, encoded, err := normalizeAndValidateConfig(doc)
	return encoded, files, err
}
