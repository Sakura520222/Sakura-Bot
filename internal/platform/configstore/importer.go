// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package configstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// LegacyImportReport 记录启动期本地历史状态文件向默认租户导入的幂等结果（RFC §3.2 / §4.3.2）。
type LegacyImportReport struct {
	ConfigImported     bool
	WatermarksImported int
	PollsImported      bool
	ArchivedFiles      []string
	// SecretsRedacted 表示本次启动清洗掉明文凭据的已导入命名空间数量（含早期版本已写入的旧快照）。
	SecretsRedacted int
}

// legacyDomainNamespaces 定义按领域拆分 config.json 的初始命名空间，便于 3.0 业务模块渐进按命名空间读取。
func legacyDomainNamespaces() map[string][]string {
	return map[string][]string{
		NamespaceChannels:    {"channels", "channel_settings", "summary_channels"},
		NamespaceGuard:       {"guard", "moderation"},
		NamespaceAI:          {"ai", "ai_profiles", "ai_providers", "prompts", "qa_quota", "qa_assistant"},
		NamespaceForwarding:  {"forwarding", "forwarding_rules"},
		NamespaceInteraction: {"interaction", "poll", "welcome"},
		NamespaceSchedules:   {"schedules", "summary_schedule"},
	}
}

// ImportLegacyDataDir 幂等导入 2.6.x 本地配置文件到当前 TenantContext（默认租户）：
//   - data/config.json -> tenant_configs(namespace='legacy_config') + 按领域拆分的初始命名空间
//   - data/.last_summary_time.json -> summary_watermarks
//   - data/.poll_regenerations.json -> tenant_configs(namespace='poll_regenerations')
//
// 导入的是只读快照：config.json 中的 api_key 等凭据在写入 MySQL 前一律置空（RFC §5.2.1，
// 凭据不得明文落库），真实密钥仍只存在于本地文件；早期版本已明文写入的旧快照会在每次启动时被清洗。
//
// archiveLegacy 为 true 时，导入成功后为原文件生成只读归档副本（.v2.bak）而不删除原文件，
// 保障自部署过渡期与回滚安全。
func ImportLegacyDataDir(ctx context.Context, store *Store, dataDir string, archiveLegacy bool) (*LegacyImportReport, error) {
	return importLegacy(ctx, store, dataDir, archiveLegacy, true)
}

// ImportLegacyConfiguration maintains and scrubs the compatibility views after
// the runtime owns the complete summary and poll documents. It skips legacy state files.
func ImportLegacyConfiguration(ctx context.Context, store *Store, dataDir string, archiveLegacy bool) (*LegacyImportReport, error) {
	return importLegacy(ctx, store, dataDir, archiveLegacy, false)
}

func importLegacy(ctx context.Context, store *Store, dataDir string, archiveLegacy, importStates bool) (*LegacyImportReport, error) {
	report := &LegacyImportReport{}
	if strings.TrimSpace(dataDir) == "" {
		return report, nil
	}

	// Already imported snapshots need scrubbing even if the local configuration is gone.
	scrubbed, err := scrubImportedSecrets(ctx, store)
	report.SecretsRedacted = scrubbed
	if err != nil {
		return report, fmt.Errorf("清洗已导入配置中的明文凭据失败: %w", err)
	}

	// 1. 导入 data/config.json（若存在）。
	configPath := filepath.Join(dataDir, "config.json")
	if raw, ok, err := readOptionalFile(configPath); err != nil {
		return report, fmt.Errorf("读取 %s 失败: %w", configPath, err)
	} else if ok {
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return report, fmt.Errorf("解析 %s 失败: %w", configPath, err)
		}
		redactSecretValues(parsed)
		inserted, err := store.PutIfAbsent(ctx, NamespaceLegacyConfig, parsed, legacyImporter)
		if err != nil {
			return report, fmt.Errorf("导入 legacy_config 失败: %w", err)
		}
		report.ConfigImported = inserted

		// 按领域拆解核心配置命名空间，便于 3.0 业务模块渐进按命名空间读取。
		for ns, keys := range legacyDomainNamespaces() {
			sub := make(map[string]any)
			for _, k := range keys {
				if v, exists := parsed[k]; exists {
					sub[k] = v
				}
			}
			if len(sub) > 0 {
				if _, err := store.PutIfAbsent(ctx, ns, sub, legacyImporter); err != nil {
					return report, fmt.Errorf("导入领域配置 %s 失败: %w", ns, err)
				}
			}
		}

		if inserted && archiveLegacy {
			if arch, err := writeReadOnlyArchive(configPath, raw); err == nil && arch != "" {
				report.ArchivedFiles = append(report.ArchivedFiles, arch)
			}
		}
	}

	// 2. 导入 data/.last_summary_time.json（若存在）。
	if !importStates {
		return report, nil
	}
	watermarkPath := filepath.Join(dataDir, ".last_summary_time.json")
	if raw, ok, err := readOptionalFile(watermarkPath); err != nil {
		return report, fmt.Errorf("读取 %s 失败: %w", watermarkPath, err)
	} else if ok {
		var watermarks map[string]any
		if err := json.Unmarshal(raw, &watermarks); err != nil {
			return report, fmt.Errorf("解析 %s 失败: %w", watermarkPath, err)
		}
		for chKey, val := range watermarks {
			ts, ok := parseLegacyTimestamp(val)
			if !ok {
				continue
			}
			var tgChatPtr *int64
			if id, ok := tenant.ParseTelegramChatID(chKey); ok {
				tgChatPtr = &id
			}
			if err := store.UpsertSummaryWatermark(ctx, chKey, tgChatPtr, ts); err != nil {
				return report, fmt.Errorf("导入频道 %q 总结水位线失败: %w", chKey, err)
			}
			report.WatermarksImported++
		}
		if report.WatermarksImported > 0 && archiveLegacy {
			if arch, err := writeReadOnlyArchive(watermarkPath, raw); err == nil && arch != "" {
				report.ArchivedFiles = append(report.ArchivedFiles, arch)
			}
		}
	}

	// 3. 导入 data/.poll_regenerations.json（若存在）。
	pollPath := filepath.Join(dataDir, ".poll_regenerations.json")
	if raw, ok, err := readOptionalFile(pollPath); err != nil {
		return report, fmt.Errorf("读取 %s 失败: %w", pollPath, err)
	} else if ok {
		if !json.Valid(raw) {
			return report, fmt.Errorf("解析 %s 失败: 非法 JSON", pollPath)
		}
		inserted, err := store.PutIfAbsent(ctx, NamespacePollState, json.RawMessage(raw), legacyImporter)
		if err != nil {
			return report, fmt.Errorf("导入 poll_regenerations 失败: %w", err)
		}
		report.PollsImported = inserted
		if inserted && archiveLegacy {
			if arch, err := writeReadOnlyArchive(pollPath, raw); err == nil && arch != "" {
				report.ArchivedFiles = append(report.ArchivedFiles, arch)
			}
		}
	}

	return report, nil
}

// legacyImporter 是导入器写入配置时使用的 updated_by 标记，同时用于识别「仍只是 2.6.x 只读快照」的命名空间行。
const legacyImporter = "legacy_importer"

// scrubImportedSecrets 清洗早期版本导入时原样写入 MySQL 的明文凭据（如 ai_profiles[].api_key），
// 返回被改写的命名空间数量。仅处理 updated_by 仍为 legacy_importer 的行：一旦某个命名空间被 3.0 业务代码
// 接管写入（携带自己的 updated_by），其内容不再属于导入快照，清洗绝不触碰，避免误清业务层保存的凭据。
func scrubImportedSecrets(ctx context.Context, store *Store) (int, error) {
	namespaces := []string{NamespaceLegacyConfig}
	for ns := range legacyDomainNamespaces() {
		namespaces = append(namespaces, ns)
	}

	scrubbed := 0
	for _, ns := range namespaces {
		entry, err := store.Get(ctx, ns)
		if errors.Is(err, ErrConfigNotFound) {
			continue
		}
		if err != nil {
			return scrubbed, err
		}
		if entry.UpdatedBy != legacyImporter {
			continue
		}
		changed, cleaned, err := redactSecretJSON(entry.Payload)
		if err != nil {
			return scrubbed, fmt.Errorf("解析 %s 载荷失败: %w", ns, err)
		}
		if !changed {
			continue
		}
		if _, err := store.Put(ctx, ns, cleaned, legacyImporter, entry.Version); err != nil {
			// 并发实例（多副本启动）已完成同一清洗时视为成功。
			if errors.Is(err, ErrVersionConflict) {
				continue
			}
			return scrubbed, fmt.Errorf("回写 %s 脱敏载荷失败: %w", ns, err)
		}
		scrubbed++
	}
	return scrubbed, nil
}

// redactSecretJSON 解析已存储的 JSON 载荷并把凭据字段置空，保持数值字面量不变。
func redactSecretJSON(raw json.RawMessage) (changed bool, cleaned json.RawMessage, err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var node any
	if err := dec.Decode(&node); err != nil {
		return false, nil, err
	}
	if !redactSecretValues(node) {
		return false, raw, nil
	}
	encoded, err := json.Marshal(node)
	if err != nil {
		return false, nil, err
	}
	return true, encoded, nil
}

var (
	// secretConfigExactKeys 精确匹配的凭据字段名（大小写无关）。
	secretConfigExactKeys = map[string]struct{}{
		"api_key": {}, "apikey": {}, "token": {}, "secret": {}, "password": {},
		"bot_token": {}, "private_key": {}, "authorization": {},
	}
	// secretConfigKeySuffixes 匹配凭据字段的单数后缀（如 openai_api_key、qa_bot_token）。
	// 刻意不含复数形式，避免把 max_tokens 之类的数值配置误判为凭据。
	secretConfigKeySuffixes = []string{
		"_api_key", "_apikey", "_token", "_secret", "_password", "_private_key", "_secret_key", "_access_key",
	}
)

// isSecretConfigKey 判断配置字段名是否属于凭据类字段。
func isSecretConfigKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if _, ok := secretConfigExactKeys[lower]; ok {
		return true
	}
	for _, suffix := range secretConfigKeySuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// redactSecretValues 递归把凭据类字段的非空字符串值置空，返回是否发生改写。
func redactSecretValues(node any) bool {
	switch v := node.(type) {
	case map[string]any:
		changed := false
		for key, val := range v {
			if isSecretConfigKey(key) {
				if s, ok := val.(string); ok && s != "" {
					v[key] = ""
					changed = true
				}
				continue
			}
			if redactSecretValues(val) {
				changed = true
			}
		}
		return changed
	case []any:
		changed := false
		for _, item := range v {
			if redactSecretValues(item) {
				changed = true
			}
		}
		return changed
	default:
		return false
	}
}

func readOptionalFile(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, false, nil
	}
	return data, true, nil
}

func writeReadOnlyArchive(origPath string, content []byte) (string, error) {
	archPath := origPath + ".v2.archived"
	if _, err := os.Stat(archPath); err == nil {
		return "", nil
	}
	if err := os.WriteFile(archPath, content, 0o600); err != nil {
		return "", err
	}
	return archPath, nil
}

func parseLegacyTimestamp(v any) (time.Time, bool) {
	switch val := v.(type) {
	case float64:
		if val <= 0 {
			return time.Time{}, false
		}
		return time.Unix(int64(val), 0).UTC(), true
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05.999999",
			"2006-01-02 15:04:05",
			"2006-01-02T15:04:05.999999",
			"2006-01-02T15:04:05",
		} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC(), true
			}
		}
	}
	return time.Time{}, false
}
