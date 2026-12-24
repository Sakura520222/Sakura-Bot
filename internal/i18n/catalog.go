// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package i18n

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

//go:embed locales/*.json
var localeCatalogFS embed.FS

// 3.0 首批支持的四语种常量（RFC §12.1）。
const (
	LangZhTW = "zh-TW"
	LangJaJP = "ja-JP"
)

// SupportedLocales 返回平台 P0 阶段正式支持的语言列表（固定顺序）。
var SupportedLocales = []string{LangZhCN, LangEnUS, LangZhTW, LangJaJP}

var (
	// catalogMessages 存储从单源 locales/*.json 加载的 3.0 词典（按语言索引）。
	catalogMessages map[string]map[string]string
	// MessagesZhTW 与 MessagesJaJP 供扩展语言查找与回退。
	MessagesZhTW map[string]string
	MessagesJaJP map[string]string
)

func init() {
	catalogMessages = make(map[string]map[string]string, len(SupportedLocales))
	for _, lang := range SupportedLocales {
		raw, err := localeCatalogFS.ReadFile("locales/" + lang + ".json")
		if err != nil {
			panic(fmt.Sprintf("加载内置语言包 locales/%s.json 失败: %v", lang, err))
		}
		var dict map[string]string
		if err := json.Unmarshal(raw, &dict); err != nil {
			panic(fmt.Sprintf("解析内置语言包 locales/%s.json 失败: %v", lang, err))
		}
		catalogMessages[lang] = dict
	}
	// 将 3.0 单源词典并入基础字典，保证 Text(ctx, key, params) 无缝查得新旧全部键。
	maps.Copy(MessagesZhCN, catalogMessages[LangZhCN])
	maps.Copy(MessagesEnUS, catalogMessages[LangEnUS])
	MessagesZhTW = maps.Clone(catalogMessages[LangZhTW])
	MessagesJaJP = maps.Clone(catalogMessages[LangJaJP])
}

// IsSupportedLocale 判断语言码是否在平台支持列表中。
func IsSupportedLocale(lang string) bool {
	return slices.Contains(SupportedLocales, lang)
}

// NormalizeLocale 将浏览器/Telegram 传来的语言标签（如 zh-hans, zh_TW, en-GB, ja）
// 归一化为平台标准语言码；不识别时返回空串。
func NormalizeLocale(raw string) string {
	s := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, "_", "-")))
	if s == "" {
		return ""
	}
	// 去掉权重参数（如 zh-CN;q=0.9）。
	if idx := strings.IndexByte(s, ';'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	switch {
	case s == "zh-tw" || s == "zh-hk" || s == "zh-mo" || strings.HasPrefix(s, "zh-hant"):
		return LangZhTW
	case s == "zh" || s == "zh-cn" || s == "zh-sg" || strings.HasPrefix(s, "zh-hans"):
		return LangZhCN
	case s == "en" || strings.HasPrefix(s, "en-"):
		return LangEnUS
	case s == "ja" || strings.HasPrefix(s, "ja-"):
		return LangJaJP
	default:
		return ""
	}
}

// ParseAcceptLanguage 从 HTTP Accept-Language 头解析首个受支持的平台语言。
func ParseAcceptLanguage(header string) string {
	for _, part := range strings.Split(header, ",") {
		if norm := NormalizeLocale(part); norm != "" {
			return norm
		}
	}
	return ""
}

// ResolvePersonalLocale 实现 RFC §12.3「私聊 Bot / WebUI / 个人通知」语言解析链：
//  1. 用户显式偏好（platform_users.locale）
//  2. Telegram 客户端 language_code / 浏览器 Accept-Language
//  3. 租户默认语言（tenants.default_locale）
//  4. 平台默认语言（platformDefault，兜底 zh-CN）
func ResolvePersonalLocale(userPref, clientLang, tenantDefault, platformDefault string) string {
	for _, candidate := range []string{
		NormalizeLocale(userPref),
		ParseAcceptLanguage(clientLang),
		NormalizeLocale(tenantDefault),
		NormalizeLocale(platformDefault),
	} {
		if candidate != "" {
			return candidate
		}
	}
	return LangZhCN
}

// ResolveGroupLocale 实现 RFC §12.3「群聊公开提示 / 频道发布 / 公共 Wiki」语言解析链：
// 严格忽略个别管理员的个人语言偏好，仅依次取：
//  1. 社区默认语言（communities.locale）
//  2. 租户默认语言（tenants.default_locale）
//  3. 平台默认语言（platformDefault，兜底 zh-CN）
func ResolveGroupLocale(communityLocale, tenantDefault, platformDefault string) string {
	for _, candidate := range []string{
		NormalizeLocale(communityLocale),
		NormalizeLocale(tenantDefault),
		NormalizeLocale(platformDefault),
	} {
		if candidate != "" {
			return candidate
		}
	}
	return LangZhCN
}

// WithPersonalLocale 按私聊/WebUI 解析链计算语言并注入 ctx。
func WithPersonalLocale(ctx context.Context, userPref, clientLang, tenantDefault, platformDefault string) context.Context {
	return WithLanguage(ctx, ResolvePersonalLocale(userPref, clientLang, tenantDefault, platformDefault))
}

// WithGroupLocale 按群聊/频道公开场景解析链计算语言并注入 ctx。
func WithGroupLocale(ctx context.Context, communityLocale, tenantDefault, platformDefault string) context.Context {
	return WithLanguage(ctx, ResolveGroupLocale(communityLocale, tenantDefault, platformDefault))
}

// CatalogKeys 返回 3.0 单源 JSON 词典中基准语言（zh-CN）的全部键（有序）。
func CatalogKeys() []string {
	base := catalogMessages[LangZhCN]
	keys := make([]string, 0, len(base))
	for k := range base {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ValidateLocaleCatalogs 是 CI 完整性门禁（RFC §12.4）：
// 校验所有受支持语言的 3.0 单源词典无缺失 Key、无多余未登记 Key、无空译文，
// 且所有 {placeholder} 插值变量集合与基准语言完全一致。
func ValidateLocaleCatalogs() []string {
	base := catalogMessages[LangZhCN]
	var issues []string
	for _, lang := range SupportedLocales {
		dict := catalogMessages[lang]
		if len(dict) == 0 {
			issues = append(issues, fmt.Sprintf("语言 %s 词典为空", lang))
			continue
		}
		for _, k := range CatalogKeys() {
			baseVal := base[k]
			val, ok := dict[k]
			if !ok {
				issues = append(issues, fmt.Sprintf("[%s] 缺少键 %q", lang, k))
				continue
			}
			if strings.TrimSpace(val) == "" {
				issues = append(issues, fmt.Sprintf("[%s] 键 %q 译文为空", lang, k))
				continue
			}
			baseVars := extractPlaceholders(baseVal)
			valVars := extractPlaceholders(val)
			if !slices.Equal(baseVars, valVars) {
				issues = append(issues, fmt.Sprintf("[%s] 键 %q 占位符不匹配: base=%v got=%v", lang, k, baseVars, valVars))
			}
		}
		for k := range dict {
			if _, ok := base[k]; !ok {
				issues = append(issues, fmt.Sprintf("[%s] 存在基准词典未定义的孤立键 %q", lang, k))
			}
		}
	}
	return issues
}

func extractPlaceholders(tmpl string) []string {
	set := make(map[string]struct{})
	for i := 0; i < len(tmpl); {
		if tmpl[i] == '{' {
			if i+1 < len(tmpl) && tmpl[i+1] == '{' {
				i += 2
				continue
			}
			end := strings.IndexByte(tmpl[i:], '}')
			if end <= 1 {
				break
			}
			field := tmpl[i+1 : i+end]
			if idx := strings.IndexAny(field, "!:"); idx >= 0 {
				field = field[:idx]
			}
			if field != "" {
				set[field] = struct{}{}
			}
			i += end + 1
			continue
		}
		i++
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
