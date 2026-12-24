// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package configstore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// TestImportRedactsSecretsAndScrubsLegacySnapshots 锁定凭据不得明文落库（RFC §5.2.1）：
//  1. 首次导入 config.json 时即把 api_key 等凭据置空，非凭据字段原样保留；
//  2. 早期版本已原样写入 MySQL 的旧快照在下次启动时被自动清洗；
//  3. 已被 3.0 业务代码接管（updated_by 不再是导入器）的命名空间绝不触碰。
func TestImportRedactsSecretsAndScrubsLegacySnapshots(t *testing.T) {
	store := setupTestConfigStore(t)
	dir := t.TempDir()
	secrets := []string{"sk-legacy-secret", "sk-primary-secret", "sk-provider-secret"}
	configJSON := `{
		"channels": ["https://t.me/demo"],
		"ai": {"model": "deepseek-chat", "api_key": "sk-legacy-secret", "max_tokens": 4096},
		"ai_profiles": [
			{"name": "Primary", "provider": "openai", "api_key": "sk-primary-secret", "base_url": "https://primary.example/v1", "model": "m1"}
		],
		"ai_providers": [
			{"name": "OpenAI", "openai_api_key": "sk-provider-secret", "models": ["gpt"]}
		]
	}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := tenant.WithContext(context.Background(), tenant.DefaultSelfHostedContext("bootstrap", "zh-CN"))

	assertNoSecrets := func(step string) {
		t.Helper()
		for _, ns := range []string{NamespaceLegacyConfig, NamespaceAI} {
			entry, err := store.Get(ctx, ns)
			if err != nil {
				t.Fatalf("%s: 读取 %s 失败: %v", step, ns, err)
			}
			for _, secret := range secrets {
				if strings.Contains(string(entry.Payload), secret) {
					t.Fatalf("%s: %s 载荷仍含明文凭据 %q: %s", step, ns, secret, entry.Payload)
				}
			}
		}
	}

	// 1. 首次导入即脱敏。
	rep, err := ImportLegacyDataDir(ctx, store, dir, false)
	if err != nil {
		t.Fatalf("首次导入失败: %v", err)
	}
	if !rep.ConfigImported || rep.SecretsRedacted != 0 {
		t.Fatalf("首次导入应写入配置且无需二次清洗: %+v", rep)
	}
	assertNoSecrets("首次导入")

	aiEntry, err := store.Get(ctx, NamespaceAI)
	if err != nil {
		t.Fatalf("读取 ai 命名空间失败: %v", err)
	}
	var aiNS struct {
		AI         map[string]any   `json:"ai"`
		AIProfiles []map[string]any `json:"ai_profiles"`
		Providers  []map[string]any `json:"ai_providers"`
	}
	if err := json.Unmarshal(aiEntry.Payload, &aiNS); err != nil {
		t.Fatalf("解析 ai 载荷失败: %v", err)
	}
	if aiNS.AI["api_key"] != "" || aiNS.AI["model"] != "deepseek-chat" || aiNS.AI["max_tokens"] != float64(4096) {
		t.Fatalf("ai 凭据应置空且非凭据字段保持原样: %s", aiEntry.Payload)
	}
	if len(aiNS.AIProfiles) != 1 || aiNS.AIProfiles[0]["api_key"] != "" || aiNS.AIProfiles[0]["base_url"] != "https://primary.example/v1" {
		t.Fatalf("ai_profiles 凭据应置空且其余字段保留: %s", aiEntry.Payload)
	}
	if len(aiNS.Providers) != 1 || aiNS.Providers[0]["openai_api_key"] != "" || aiNS.Providers[0]["name"] != "OpenAI" {
		t.Fatalf("ai_providers 凭据应置空且其余字段保留: %s", aiEntry.Payload)
	}

	// 2. 模拟早期版本原样写入的旧快照（updated_by 仍为导入器）：下次启动必须自动清洗。
	leaky := json.RawMessage(`{"ai":{"api_key":"sk-leaky-top"},"ai_profiles":[{"name":"Leaky","api_key":"sk-leaky-secret"}]}`)
	if _, err := store.Put(ctx, NamespaceAI, leaky, legacyImporter, aiEntry.Version); err != nil {
		t.Fatalf("写入含明文凭据的旧快照失败: %v", err)
	}
	rep, err = ImportLegacyDataDir(ctx, store, dir, false)
	if err != nil {
		t.Fatalf("清洗旧快照的导入流程失败: %v", err)
	}
	if rep.SecretsRedacted != 1 {
		t.Fatalf("应恰好清洗 1 个含明文凭据的旧快照命名空间: %+v", rep)
	}
	if cleaned, err := store.Get(ctx, NamespaceAI); err != nil ||
		strings.Contains(string(cleaned.Payload), "sk-leaky") || cleaned.Version != aiEntry.Version+2 {
		t.Fatalf("旧快照应被脱敏并以新版本写回: version=%d payload=%s err=%v", cleaned.Version, cleaned.Payload, err)
	}

	// 3. 已被 3.0 业务模块接管的命名空间不再是导入快照，即使字段名形似凭据也绝不被清洗。
	businessOwned := json.RawMessage(`{"ai":{"api_key":"enc:v1:business-owned-ciphertext"}}`)
	owned, err := store.Get(ctx, NamespaceAI)
	if err != nil {
		t.Fatalf("读取 ai 命名空间失败: %v", err)
	}
	if _, err := store.Put(ctx, NamespaceAI, businessOwned, "ai-module", owned.Version); err != nil {
		t.Fatalf("写入业务接管的命名空间失败: %v", err)
	}
	rep, err = ImportLegacyDataDir(ctx, store, dir, false)
	if err != nil {
		t.Fatalf("导入流程失败: %v", err)
	}
	if rep.SecretsRedacted != 0 {
		t.Fatalf("业务接管的命名空间不得被清洗: %+v", rep)
	}
	if kept, err := store.Get(ctx, NamespaceAI); err != nil || !strings.Contains(string(kept.Payload), "enc:v1:business-owned-ciphertext") {
		t.Fatalf("业务层保存的凭据被误清: payload=%s err=%v", kept.Payload, err)
	}
}

func TestImportLegacyConfigurationScrubsWithoutReplayingState(t *testing.T) {
	store := setupTestConfigStore(t)
	ctx := tenant.WithContext(context.Background(), tenant.DefaultSelfHostedContext("bootstrap", "zh-CN"))
	otherTenant := tenant.WithContext(context.Background(), tenant.Context{TenantID: database.NewUUIDv7Hex()})
	dir := t.TempDir()
	const fixtureSecret = "synthetic-legacy-key"
	snapshot := json.RawMessage(`{"ai":{"api_key":"` + fixtureSecret + `","model":"deepseek-chat"}}`)
	entries := []struct {
		ctx       context.Context
		namespace string
		owner     string
		scrubbed  bool
	}{
		{ctx, NamespaceLegacyConfig, legacyImporter, true},
		{ctx, NamespaceAI, legacyImporter, true},
		{ctx, NamespaceGuard, "guard-module", false},
		{ctx, "unrelated_fixture", legacyImporter, false},
		{otherTenant, NamespaceAI, legacyImporter, false},
	}
	for _, row := range entries {
		if _, err := store.Put(row.ctx, row.namespace, snapshot, row.owner, 0); err != nil {
			t.Fatalf("seed %s: %v", row.namespace, err)
		}
	}
	const channelKey = "-1001234567890"
	if err := os.WriteFile(filepath.Join(dir, ".last_summary_time.json"), []byte(`{"`+channelKey+`":"2026-11-20T12:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".poll_regenerations.json"), []byte(`{"entries":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := ImportLegacyConfiguration(ctx, store, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if report.SecretsRedacted != 2 || report.ConfigImported || report.WatermarksImported != 0 || report.PollsImported || len(report.ArchivedFiles) != 0 {
		t.Fatalf("unexpected configuration-only import report: %+v", report)
	}
	for _, row := range entries {
		entry, err := store.Get(row.ctx, row.namespace)
		if err != nil {
			t.Fatalf("read %s: %v", row.namespace, err)
		}
		if row.scrubbed {
			if entry.Version != 2 || strings.Contains(string(entry.Payload), fixtureSecret) || !strings.Contains(string(entry.Payload), `"model":"deepseek-chat"`) {
				t.Fatalf("compatibility snapshot %s was not redacted in place", row.namespace)
			}
		} else if entry.Version != 1 || string(entry.Payload) != string(snapshot) {
			t.Fatalf("snapshot outside scrub scope changed in %s", row.namespace)
		}
	}
	if _, found, err := store.GetSummaryWatermark(ctx, channelKey); err != nil || found {
		t.Fatalf("configuration-only import replayed summary state: found=%v err=%v", found, err)
	}
	if _, err := store.Get(ctx, NamespacePollState); !errors.Is(err, ErrConfigNotFound) {
		t.Fatalf("configuration-only import replayed poll state: %v", err)
	}
}

func TestIsSecretConfigKey(t *testing.T) {
	for _, key := range []string{"api_key", "API_KEY", "openai_api_key", "qa_bot_token", "client_secret", "password", "private_key", "max_token"} {
		if !isSecretConfigKey(key) {
			t.Fatalf("%q 应识别为凭据字段", key)
		}
	}
	for _, key := range []string{"max_tokens", "token_limit", "api_keys_count", "model", "base_url", "channel_token_count", "secretary"} {
		if isSecretConfigKey(key) {
			t.Fatalf("%q 不应被误判为凭据字段", key)
		}
	}
}
