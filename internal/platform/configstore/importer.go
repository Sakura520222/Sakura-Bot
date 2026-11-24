// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package configstore

import (
	"context"
	"encoding/json"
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
}

// ImportLegacyDataDir 幂等导入 2.6.x 本地配置文件到当前 TenantContext（默认租户）：
//   - data/config.json -> tenant_configs(namespace='legacy_config') + 按领域拆分的初始命名空间
//   - data/.last_summary_time.json -> summary_watermarks
//   - data/.poll_regenerations.json -> tenant_configs(namespace='poll_regenerations')
//
// archiveLegacy 为 true 时，导入成功后为原文件生成只读归档副本（.v2.bak）而不删除原文件，
// 保障自部署过渡期与回滚安全。
func ImportLegacyDataDir(ctx context.Context, store *Store, dataDir string, archiveLegacy bool) (*LegacyImportReport, error) {
	report := &LegacyImportReport{}
	if strings.TrimSpace(dataDir) == "" {
		return report, nil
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
		inserted, err := store.PutIfAbsent(ctx, NamespaceLegacyConfig, parsed, "legacy_importer")
		if err != nil {
			return report, fmt.Errorf("导入 legacy_config 失败: %w", err)
		}
		report.ConfigImported = inserted

		// 按领域拆解核心配置命名空间，便于 3.0 业务模块渐进按命名空间读取。
		domainSlices := map[string][]string{
			NamespaceChannels:    {"channels", "channel_settings", "summary_channels"},
			NamespaceGuard:       {"guard", "moderation"},
			NamespaceAI:          {"ai", "ai_profiles", "ai_providers", "prompts", "qa_quota", "qa_assistant"},
			NamespaceForwarding:  {"forwarding", "forwarding_rules"},
			NamespaceInteraction: {"interaction", "poll", "welcome"},
			NamespaceSchedules:   {"schedules", "summary_schedule"},
		}
		for ns, keys := range domainSlices {
			sub := make(map[string]any)
			for _, k := range keys {
				if v, exists := parsed[k]; exists {
					sub[k] = v
				}
			}
			if len(sub) > 0 {
				if _, err := store.PutIfAbsent(ctx, ns, sub, "legacy_importer"); err != nil {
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
		inserted, err := store.PutIfAbsent(ctx, NamespacePollState, json.RawMessage(raw), "legacy_importer")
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
