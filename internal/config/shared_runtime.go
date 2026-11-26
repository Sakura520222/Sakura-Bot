// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"
)

type VersionedDocument struct {
	Version int64
	Payload []byte
}
type DocumentRepository interface {
	Initialize(context.Context, func() ([]byte, error)) (VersionedDocument, error)
	ReadAfter(context.Context, int64) (VersionedDocument, bool, error)
	Change(context.Context, func([]byte) ([]byte, bool, error)) (VersionedDocument, error)
}
type sharedDocument struct {
	repo    DocumentRepository
	version int64
}

func (c *Config) UsesDatabaseConfig() bool {
	if c == nil || c.Env == nil {
		return false
	}
	return c.IsSaaSMode() || !strings.EqualFold(strings.TrimSpace(c.Env.Get("SAKURA_CONFIG_BACKEND")), "file")
}

// A role may connect before validating the import file. An existing database
// document remains usable if the original seed has moved or is no longer valid.
func (c *Config) InitForService() error {
	err := c.Init()
	if c.UsesDatabaseConfig() {
		return nil
	}
	return err
}
func (c *Config) readRuntime() (map[string]any, error) {
	if c.shared.Load() != nil {
		return c.getSnapshot(), nil
	}
	return c.runtime.read()
}

func decodeDocument(raw []byte) (map[string]any, error) {
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	normalized, _, err := normalizeAndValidateConfig(doc)
	return normalized, err
}
func (c *Config) AttachDocument(ctx context.Context, repo DocumentRepository) (func(), error) {
	c.writeMu.Lock()
	d, err := repo.Initialize(ctx, func() ([]byte, error) {
		doc, _, err := readAndValidateConfigFile(c.ConfigPath())
		if errors.Is(err, os.ErrNotExist) {
			doc = map[string]any{}
		} else if err != nil {
			return nil, err
		}
		_, raw, err := normalizeAndValidateConfig(doc)
		return raw, err
	})
	if err != nil {
		c.writeMu.Unlock()
		return nil, err
	}
	doc, err := decodeDocument(d.Payload)
	if err != nil {
		c.writeMu.Unlock()
		return nil, err
	}
	withPrompts, err := c.importLegacyPrompts(ctx, repo, d, doc)
	if err != nil {
		c.writeMu.Unlock()
		return nil, err
	}
	if withPrompts.Version != d.Version {
		doc, err = decodeDocument(withPrompts.Payload)
		if err != nil {
			c.writeMu.Unlock()
			return nil, err
		}
		d = withPrompts
	}
	binding := &sharedDocument{repo: repo, version: d.Version}
	c.setSnapshot(doc)
	c.version.Store(d.Version)
	c.shared.Store(binding)
	c.writeMu.Unlock()
	return func() { c.writeMu.Lock(); defer c.writeMu.Unlock(); c.shared.CompareAndSwap(binding, nil) }, nil
}

func (c *Config) applyDocumentLocked(b *sharedDocument, d VersionedDocument) (*ConfigChangedEvent, error) {
	if d.Version <= b.version {
		return nil, nil
	}
	doc, err := decodeDocument(d.Payload)
	if err != nil {
		return nil, err
	}
	old := c.getSnapshot()
	c.setSnapshot(doc)
	b.version = d.Version
	c.version.Store(d.Version)
	if configsEqualMap(old, doc) {
		return nil, nil
	}
	return &ConfigChangedEvent{Config: deepCopyMap(doc), OldConfig: old, Version: d.Version, ChangedFields: CalculateChangedFields(old, doc), Timestamp: time.Now()}, nil
}
func (c *Config) RefreshDocument(ctx context.Context) error {
	c.writeMu.Lock()
	b := c.shared.Load()
	if b == nil {
		c.writeMu.Unlock()
		return nil
	}
	d, changed, err := b.repo.ReadAfter(ctx, b.version)
	var event *ConfigChangedEvent
	if err == nil && changed {
		event, err = c.applyDocumentLocked(b, d)
	}
	c.writeMu.Unlock()
	if event != nil {
		c.publishDocumentEvent(ctx, *event)
	}
	return err
}
func (c *Config) updateDocument(mutator func(map[string]any) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c.writeMu.Lock()
	b := c.shared.Load()
	if b == nil {
		c.writeMu.Unlock()
		return errors.New("configuration backend changed")
	}
	d, err := b.repo.Change(ctx, func(raw []byte) ([]byte, bool, error) {
		old, err := decodeDocument(raw)
		if err != nil {
			return nil, false, err
		}
		updated := deepCopyMap(old)
		if err = mutator(updated); err != nil {
			return nil, false, err
		}
		normalized, encoded, err := normalizeAndValidateConfig(updated)
		if err != nil {
			return nil, false, err
		}
		return encoded, !configsEqualMap(old, normalized), nil
	})
	var event *ConfigChangedEvent
	if err == nil {
		event, err = c.applyDocumentLocked(b, d)
	}
	c.writeMu.Unlock()
	if event != nil {
		c.publishDocumentEvent(ctx, *event)
	}
	return err
}
