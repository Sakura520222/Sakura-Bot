// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package tenant

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	// TelegramChannelIDPrefix 是 Telegram Bot API / TDLib 超级群与频道的偏移基数：
	// canonical_id = -1000000000000 - raw_channel_id。
	TelegramChannelIDBase int64 = -1000000000000
)

var telegramURLPrefixes = []string{
	"https://www.t.me/",
	"https://t.me/",
	"http://www.t.me/",
	"http://t.me/",
	"https://www.telegram.me/",
	"https://telegram.me/",
	"http://www.telegram.me/",
	"http://telegram.me/",
	"www.t.me/",
	"t.me/",
	"www.telegram.me/",
	"telegram.me/",
}

// ToCanonicalChannelID 将无前缀的正整数 MTProto 频道/超级群 ID（如 wiki_channels.id）
// 转为 Bot API/TDLib 规范的带符号 BIGINT（-100<id>）。
// 若已是 -100 开头的规范 ID 或负整数群 ID，则原样返回。
func ToCanonicalChannelID(id int64) (int64, error) {
	if id == 0 {
		return 0, fmt.Errorf("telegram_chat_id 不能为 0")
	}
	if id < 0 {
		return id, nil
	}
	// 正整数按 MTProto 裸 channel_id 处理，转为 -100<id>（如 1234567890 -> -1001234567890）。
	s := "-100" + strconv.FormatInt(id, 10)
	parsed, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("无法将裸频道 ID %d 转为规范 BIGINT: %w", id, err)
	}
	return parsed, nil
}

// ParseTelegramChatID 尝试离线将各种历史频道/群组标识解析为规范带符号 BIGINT：
//   - "-1001234567890" -> -1001234567890
//   - "-987654321"     -> -987654321 (普通群)
//   - "1234567890"     -> -1001234567890 (wiki_channels 无 -100 正整数串)
//   - "https://t.me/c/1234567890" 或 "https://t.me/c/1234567890/42" -> -1001234567890
//   - "https://t.me/-1001234567890" -> -1001234567890
//
// 若输入为用户名/邀请链接（如 "@mychannel"、"https://t.me/mychannel"），返回 (0, false)，
// 需由 PeerLookup 或在线 Telegram API 解析。
func ParseTelegramChatID(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}

	// 先剥离可能的 t.me URL 前缀。
	for _, prefix := range telegramURLPrefixes {
		if strings.HasPrefix(strings.ToLower(s), prefix) {
			s = s[len(prefix):]
			break
		}
	}
	s = strings.TrimRight(s, "/")

	// 处理私有频道链接 t.me/c/<raw_id>[/<msg_id>]
	if strings.HasPrefix(strings.ToLower(s), "c/") {
		rest := s[2:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			rest = rest[:slash]
		}
		if rawID, err := strconv.ParseInt(rest, 10, 64); err == nil && rawID > 0 {
			canonical, err := ToCanonicalChannelID(rawID)
			return canonical, err == nil
		}
		return 0, false
	}

	// 处理直接携带数字 ID 的情况（兼容 NormalizeChannelID 产出的 https://t.me/-100...）
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		s = s[:slash]
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n != 0 {
		canonical, err := ToCanonicalChannelID(n)
		return canonical, err == nil
	}
	return 0, false
}

// ExtractUsernameAlias 从任意历史频道表示中提取小写用户名别名（不含 @）。
// 对纯数字 ID、私有 c/ 链接或邀请链接（+xxx / joinchat/xxx）返回空串。
func ExtractUsernameAlias(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, prefix := range telegramURLPrefixes {
		if strings.HasPrefix(strings.ToLower(s), prefix) {
			s = s[len(prefix):]
			break
		}
	}
	s = strings.TrimPrefix(s, "@")
	s = strings.TrimRight(s, "/")
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		first := s[:slash]
		if strings.EqualFold(first, "c") || strings.EqualFold(first, "joinchat") {
			return ""
		}
		s = first
	}
	if s == "" || strings.HasPrefix(s, "+") {
		return ""
	}
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return ""
	}
	return strings.ToLower(s)
}

// InferChatType 根据规范带符号 BIGINT 推断 Telegram Chat 类型。
func InferChatType(canonicalID int64) ChatType {
	if canonicalID <= TelegramChannelIDBase {
		return ChatTypeChannel
	}
	return ChatTypeGroup
}

// PeerLookup 定义通过历史用户名解析规范 telegram_chat_id 的查询接口（如 *.peers.json 或 wiki_channel_aliases）。
type PeerLookup interface {
	LookupByUsername(username string) (int64, bool)
}

// MapPeerLookup 基于内存映射实现 PeerLookup（键为小写用户名）。
type MapPeerLookup map[string]int64

// LookupByUsername 按大小写无关用户名查找规范 telegram_chat_id。
func (m MapPeerLookup) LookupByUsername(username string) (int64, bool) {
	if len(m) == 0 {
		return 0, false
	}
	id, ok := m[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(username), "@"))]
	return id, ok && id != 0
}

// LoadPeerLookupFromFile 读取 gotd 本地 *.peers.json 缓存并构建用户名 → 规范 BIGINT 查找表。
// 兼容常见对象数组或 map[string]entry 结构；文件缺失时返回空查找表而非错误。
func LoadPeerLookupFromFile(path string) (MapPeerLookup, error) {
	out := make(MapPeerLookup)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}

	var generic any
	if err := json.Unmarshal(data, &generic); err != nil {
		return nil, fmt.Errorf("解析 peers 缓存文件 %s 失败: %w", path, err)
	}
	collectPeerEntries(generic, out)
	return out, nil
}

func collectPeerEntries(node any, out MapPeerLookup) {
	switch v := node.(type) {
	case map[string]any:
		// 识别含 username + id/channel_id/chat_id 字段的实体对象。
		if u, ok := v["username"].(string); ok && strings.TrimSpace(u) != "" {
			for _, idKey := range []string{"telegram_chat_id", "chat_id", "channel_id", "id"} {
				if rawID, ok := asInt64(v[idKey]); ok && rawID != 0 {
					if canonical, err := ToCanonicalChannelID(rawID); err == nil {
						out[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(u), "@"))] = canonical
						break
					}
				}
			}
		}
		for _, child := range v {
			collectPeerEntries(child, out)
		}
	case []any:
		for _, item := range v {
			collectPeerEntries(item, out)
		}
	}
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		parsed, err := n.Int64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

// ChannelNormalizationResult 表示一条存量频道标识的归一化清洗结果（RFC §4.3.2）。
type ChannelNormalizationResult struct {
	LegacyKey      string
	TelegramChatID int64
	UsernameAlias  string
	Resolved       bool
	Source         string // "direct_id" | "peer_cache" | "unresolved"
}

// NormalizeLegacyChannels 批量清洗历史频道字符串，返回确定性映射计划。
// 无法离线解析的用户名会标记 Resolved=false，待主 Bot 首次启动在线补齐或由管理员在 WebUI 确认。
func NormalizeLegacyChannels(entries []string, lookup PeerLookup) []ChannelNormalizationResult {
	results := make([]ChannelNormalizationResult, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, raw := range entries {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}

		alias := ExtractUsernameAlias(trimmed)
		if id, ok := ParseTelegramChatID(trimmed); ok {
			results = append(results, ChannelNormalizationResult{
				LegacyKey:      trimmed,
				TelegramChatID: id,
				UsernameAlias:  alias,
				Resolved:       true,
				Source:         "direct_id",
			})
			continue
		}
		if alias != "" && lookup != nil {
			if id, ok := lookup.LookupByUsername(alias); ok {
				canonical, err := ToCanonicalChannelID(id)
				if err == nil {
					results = append(results, ChannelNormalizationResult{
						LegacyKey:      trimmed,
						TelegramChatID: canonical,
						UsernameAlias:  alias,
						Resolved:       true,
						Source:         "peer_cache",
					})
					continue
				}
			}
		}
		results = append(results, ChannelNormalizationResult{
			LegacyKey:     trimmed,
			UsernameAlias: alias,
			Resolved:      false,
			Source:        "unresolved",
		})
	}
	return results
}
