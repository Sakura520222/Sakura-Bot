// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

var (
	ErrDeploymentEnvironmentUnavailable = errors.New("deployment environment is unavailable")
	ErrDeploymentEnvironmentInput       = errors.New("invalid deployment environment setting")
)

const ApplyDeploymentEnvironment = "deployment_environment"

type deploymentField struct {
	kind      string
	secret    bool
	dedicated bool
	legacyAI  bool
	validate  func(string) bool
}

// Each setting is read after the MySQL configuration has been attached. The
// installation can still connect to its database and unlock secrets at boot.
var deploymentFields = map[string]deploymentField{
	KeyLLMAPIKey:            {kind: "text", secret: true, legacyAI: true},
	KeyDeepseekAPIKey:       {kind: "text", secret: true, legacyAI: true},
	KeyLLMBaseURL:           {kind: "url", legacyAI: true},
	KeyLLMModel:             {kind: "text", legacyAI: true},
	KeyEmbeddingAPIKey:      {kind: "text", secret: true, legacyAI: true},
	KeyEmbeddingAPIBase:     {kind: "url", legacyAI: true},
	KeyEmbeddingModel:       {kind: "text", legacyAI: true},
	KeyEmbeddingDimension:   {kind: "integer", legacyAI: true},
	KeyRerankerAPIKey:       {kind: "text", secret: true, legacyAI: true},
	KeyRerankerAPIBase:      {kind: "url", legacyAI: true},
	KeyRerankerModel:        {kind: "text", legacyAI: true},
	KeyRerankerTopK:         {kind: "integer", legacyAI: true},
	KeyRerankerFinal:        {kind: "integer", legacyAI: true},
	KeyQABotUserLimit:       {kind: "integer", legacyAI: true},
	KeyQABotDailyLimit:      {kind: "integer", legacyAI: true},
	KeyQABotUsername:        {kind: "text"},
	KeyReportAdminIDs:       {kind: "text"},
	KeyChannelIndexURL:      {kind: "url"},
	KeyChannelIndexPrefix:   {kind: "text"},
	KeyChannelIndexUsername: {kind: "text"},
	KeyChannelIndexPassword: {kind: "text", secret: true},
	"SAKURA_METRICS_TOKEN":  {kind: "text", secret: true},
	keyHostedUserBots:       {kind: "boolean", dedicated: true},
}

type DeploymentEnvironmentRepository interface {
	DocumentRepository
	ChangeAt(context.Context, int64, func([]byte) ([]byte, bool, error)) (VersionedDocument, error)
}

type deploymentEnvironment struct {
	repo    DeploymentEnvironmentRepository
	version int64
	applied map[string]string
	fields  map[string]deploymentField
}

type deploymentEnvironmentRecord struct {
	Settings      map[string]string `json:"settings"`
	Active        map[string]string `json:"active"`
	ActiveVersion int64             `json:"active_version"`
	RetiredAI     map[string]string `json:"retired_ai"`
}

type DeploymentSetting struct {
	Key    string  `json:"key"`
	Kind   string  `json:"kind"`
	Set    bool    `json:"set"`
	Secret bool    `json:"secret"`
	Value  *string `json:"value,omitempty"`
}

type DeploymentSettings struct {
	Version        int64               `json:"version"`
	AppliedVersion int64               `json:"applied_version"`
	ActiveVersion  int64               `json:"active_version"`
	Pending        bool                `json:"pending"`
	Settings       []DeploymentSetting `json:"settings"`
}

func decodeDeploymentEnvironment(payload []byte, fields map[string]deploymentField) (deploymentEnvironmentRecord, error) {
	var record deploymentEnvironmentRecord
	if err := json.Unmarshal(payload, &record); err != nil || record.Settings == nil || record.Active == nil || record.ActiveVersion < 1 {
		return record, ErrDeploymentEnvironmentInput
	}
	for _, values := range []map[string]string{record.Settings, record.Active} {
		for key := range values {
			if _, ok := fields[key]; !ok {
				return record, ErrDeploymentEnvironmentInput
			}
		}
	}
	return record, nil
}

func (c *Config) AttachDeploymentEnvironment(ctx context.Context, repo DeploymentEnvironmentRepository) (func(), error) {
	binding, err := c.loadEnvironment(ctx, repo, deploymentFields)
	if err != nil {
		return nil, err
	}
	c.Env.deployment.Store(binding)
	return func() { c.Env.deployment.CompareAndSwap(binding, nil) }, nil
}

func (c *Config) loadEnvironment(ctx context.Context, repo DeploymentEnvironmentRepository, fields map[string]deploymentField) (*deploymentEnvironment, error) {
	doc, err := repo.Initialize(ctx, func() ([]byte, error) {
		values := make(map[string]string)
		for key := range fields {
			if v, ok := c.Env.values[key]; ok {
				values[key] = v
			}
		}
		return json.Marshal(deploymentEnvironmentRecord{Settings: values, Active: values, ActiveVersion: 1})
	})
	if err != nil {
		return nil, err
	}
	record, err := decodeDeploymentEnvironment(doc.Payload, fields)
	if err != nil {
		return nil, err
	}
	return &deploymentEnvironment{repo: repo, version: record.ActiveVersion, applied: record.Active, fields: fields}, nil
}

func (c *Config) DeploymentEnvironmentEnabled() bool {
	return c.deploymentEnvironment() != nil
}

func (c *Config) deploymentEnvironment() *deploymentEnvironment {
	if c == nil || c.Env == nil {
		return nil
	}
	return c.Env.deployment.Load()
}

func (d *deploymentEnvironment) read(ctx context.Context) (int64, deploymentEnvironmentRecord, error) {
	doc, ok, err := d.repo.ReadAfter(ctx, 0)
	if err != nil {
		return 0, deploymentEnvironmentRecord{}, err
	}
	if !ok {
		return 0, deploymentEnvironmentRecord{}, ErrDeploymentEnvironmentUnavailable
	}
	record, err := decodeDeploymentEnvironment(doc.Payload, d.fields)
	return doc.Version, record, err
}

func (c *Config) GetDeploymentSettings(ctx context.Context) (DeploymentSettings, error) {
	return c.deploymentEnvironment().settings(ctx)
}

func (d *deploymentEnvironment) settings(ctx context.Context) (DeploymentSettings, error) {
	if d == nil {
		return DeploymentSettings{}, ErrDeploymentEnvironmentUnavailable
	}
	version, record, err := d.read(ctx)
	if err != nil {
		return DeploymentSettings{}, err
	}
	out := DeploymentSettings{
		Version: version, AppliedVersion: d.version, ActiveVersion: record.ActiveVersion,
		Pending:  !maps.Equal(record.Settings, record.Active) || d.version != record.ActiveVersion,
		Settings: make([]DeploymentSetting, 0, len(d.fields)),
	}
	for _, key := range slices.Sorted(maps.Keys(d.fields)) {
		field := d.fields[key]
		if field.dedicated || field.legacyAI && record.RetiredAI != nil {
			continue
		}
		v, ok := record.Settings[key]
		item := DeploymentSetting{Key: key, Kind: field.kind, Set: ok, Secret: field.secret}
		if field.kind == "url" && ok {
			if u, err := url.Parse(v); err == nil && (u.User != nil || u.RawQuery != "") {
				item.Secret = true
			}
		}
		if ok && !item.Secret {
			item.Value = &v
		}
		out.Settings = append(out.Settings, item)
	}
	return out, nil
}

func (c *Config) SaveDeploymentSettings(ctx context.Context, version int64, changes map[string]*string) error {
	return c.deploymentEnvironment().save(ctx, version, changes)
}

func (d *deploymentEnvironment) save(ctx context.Context, version int64, changes map[string]*string) error {
	if version < 1 || len(changes) == 0 {
		return ErrDeploymentEnvironmentInput
	}
	if d == nil {
		return ErrDeploymentEnvironmentUnavailable
	}
	for key, value := range changes {
		field, ok := d.fields[key]
		if !ok || field.dedicated || value != nil && !field.valid(*value) {
			return ErrDeploymentEnvironmentInput
		}
	}
	return d.change(ctx, version, func(record *deploymentEnvironmentRecord) (bool, error) {
		for key := range changes {
			if d.fields[key].legacyAI && record.RetiredAI != nil {
				return false, ErrDeploymentEnvironmentInput
			}
		}
		previous := maps.Clone(record.Settings)
		for key, value := range changes {
			if value == nil {
				delete(record.Settings, key)
			} else {
				record.Settings[key] = *value
			}
		}
		return !maps.Equal(previous, record.Settings), nil
	})
}

func (c *Config) ActivateDeploymentSettings(ctx context.Context, version int64) (int64, error) {
	return c.deploymentEnvironment().activate(ctx, version, nil)
}

func (d *deploymentEnvironment) activate(ctx context.Context, version int64, validate func(deploymentEnvironmentRecord) error) (int64, error) {
	if version < 1 {
		return 0, ErrDeploymentEnvironmentInput
	}
	var activeVersion int64
	err := d.change(ctx, version, func(record *deploymentEnvironmentRecord) (bool, error) {
		activeVersion = record.ActiveVersion
		if maps.Equal(record.Settings, record.Active) {
			return false, nil
		}
		if validate != nil {
			if err := validate(*record); err != nil {
				return false, err
			}
		}
		record.Active = maps.Clone(record.Settings)
		record.ActiveVersion++
		activeVersion = record.ActiveVersion
		return true, nil
	})
	return activeVersion, err
}

func (c *Config) changeDeploymentEnvironment(ctx context.Context, version int64, change func(*deploymentEnvironmentRecord) (bool, error)) error {
	return c.deploymentEnvironment().change(ctx, version, change)
}

func (d *deploymentEnvironment) change(ctx context.Context, version int64, change func(*deploymentEnvironmentRecord) (bool, error)) error {
	if d == nil {
		return ErrDeploymentEnvironmentUnavailable
	}
	_, err := d.repo.ChangeAt(ctx, version, func(payload []byte) ([]byte, bool, error) {
		record, err := decodeDeploymentEnvironment(payload, d.fields)
		if err != nil {
			return nil, false, err
		}
		changed, err := change(&record)
		if err != nil || !changed {
			return nil, false, err
		}
		raw, err := json.Marshal(record)
		return raw, err == nil, err
	})
	return err
}

// RetireDeploymentAISettings runs after the provider document has committed.
// The encrypted revision history retains the earlier values and drafts.
func (c *Config) RetireDeploymentAISettings(ctx context.Context) error {
	return c.changeDeploymentEnvironment(ctx, 0, func(record *deploymentEnvironmentRecord) (bool, error) {
		if record.RetiredAI != nil {
			return false, nil
		}
		record.RetiredAI = make(map[string]string)
		for key, field := range deploymentFields {
			if !field.legacyAI {
				continue
			}
			if value, present := record.Active[key]; present {
				record.RetiredAI[key] = deploymentAssignmentDigest(key, value)
			}
			delete(record.Active, key)
			delete(record.Settings, key)
		}
		return true, nil
	})
}

func deploymentAssignmentDigest(key, value string) string {
	sum := sha256.Sum256([]byte(key + "\x00" + value))
	return hex.EncodeToString(sum[:])
}

func (f deploymentField) valid(value string) bool {
	if f.validate != nil {
		return f.validate(value)
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return false
	}
	switch f.kind {
	case "integer":
		_, err := strconv.Atoi(strings.TrimSpace(value))
		return err == nil
	case "url":
		u, err := url.Parse(value)
		return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.Fragment == ""
	default:
		return true
	}
}
