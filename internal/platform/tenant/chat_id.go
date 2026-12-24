// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package tenant

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/gotd/td/constant"
)

const (
	// TelegramChannelIDBase 是 Telegram Bot API / TDLib 超级群与频道的偏移基数：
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
// 转为 Bot API/TDLib 规范的带符号 BIGINT。已标记的群组或频道 ID 原样返回。
func ToCanonicalChannelID(id int64) (int64, error) {
	if id == 0 {
		return 0, fmt.Errorf("telegram_chat_id 不能为 0")
	}
	if id < 0 {
		marked := constant.TDLibPeerID(id)
		if marked.IsChat() || marked.IsChannel() {
			return id, nil
		}
		return 0, fmt.Errorf("无效的 Telegram 会话 ID")
	}
	if id > constant.MaxTDLibChannelID && (id < constant.MinMTProtoMonoforumID || id > constant.MaxMTProtoMonoforumID) {
		return 0, fmt.Errorf("无效的 MTProto 频道 ID")
	}
	var marked constant.TDLibPeerID
	marked.Channel(id)
	return int64(marked), nil
}

// ChannelIDs returns the raw MTProto and marked Bot API forms for a numeric channel reference.
func ChannelIDs(ref string) (raw, marked string, err error) {
	value := strings.TrimSpace(ref)
	// Reject leading plus signs, invitation links, group IDs and zero-padded aliases.
	text := strings.TrimPrefix(value, "-")
	if text == "" || text[0] < '1' || text[0] > '9' {
		return "", "", fmt.Errorf("无效频道 ID")
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return "", "", fmt.Errorf("无效频道 ID")
	}
	id, err = ToCanonicalChannelID(id)
	markedID := constant.TDLibPeerID(id)
	if err != nil || !markedID.IsChannel() {
		return "", "", fmt.Errorf("无效频道 ID")
	}
	return strconv.FormatInt(markedID.ToPlain(), 10), strconv.FormatInt(id, 10), nil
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
	path := telegramReferencePath(raw)
	if strings.HasPrefix(strings.ToLower(path), "c/") {
		path = path[2:]
		if strings.HasPrefix(path, "-") {
			return 0, false
		}
	}
	key, valid := referenceKey(path)
	if !valid || strings.HasPrefix(key, "+") {
		return 0, false
	}
	id, err := strconv.ParseInt(key, 10, 64)
	if err != nil {
		return 0, false
	}
	marked, err := ToCanonicalChannelID(id)
	return marked, err == nil
}

func telegramReferencePath(raw string) string {
	s := strings.TrimSpace(raw)
	for _, prefix := range telegramURLPrefixes {
		if strings.HasPrefix(strings.ToLower(s), prefix) {
			s = s[len(prefix):]
			break
		}
	}
	return strings.TrimRight(s, "/")
}

func referenceKey(path string) (string, bool) {
	if path == "" || strings.ContainsAny(path, "?#") {
		return "", false
	}
	key, post, hasPost := strings.Cut(path, "/")
	if hasPost {
		if len(post) == 0 || post[0] < '1' || post[0] > '9' {
			return "", false
		}
		if _, err := strconv.ParseUint(post, 10, 63); err != nil {
			return "", false
		}
	}
	return key, true
}

var usernameAlias = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}$`)

// ExtractUsernameAlias 从历史频道标识提取小写用户名。无效标识与邀请链接返回空串。
func ExtractUsernameAlias(raw string) string {
	path, ok := referenceKey(telegramReferencePath(raw))
	alias := strings.ToLower(strings.TrimPrefix(path, "@"))
	if !ok || !usernameAlias.MatchString(alias) || alias == "c" || alias == "joinchat" {
		return ""
	}
	return alias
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
// 支持当前 peers 数组与历史 channels 数组。缺失的缓存返回空表。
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
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if !json.Valid(data) {
		return nil, fmt.Errorf("无效的 peers 缓存 JSON")
	}
	if err := dec.Decode(&generic); err != nil {
		return nil, fmt.Errorf("解析 peers 缓存文件 %s 失败: %w", path, err)
	}
	collectPeerEntries(generic, out, false)
	return out, nil
}

func collectPeerEntries(node any, out MapPeerLookup, legacyChannels bool) {
	switch v := node.(type) {
	case map[string]any:
		kind, _ := v["kind"].(string)
		if kind == "channel" || kind == "" && legacyChannels {
			var id int64
			for _, field := range []string{"marked_id", "telegram_chat_id", "raw_id", "channel_id", "id"} {
				if n, ok := asInt64(v[field]); ok {
					canonical, err := ToCanonicalChannelID(n)
					if err != nil || !constant.TDLibPeerID(canonical).IsChannel() || id != 0 && id != canonical {
						return
					}
					id = canonical
				}
			}
			if id != 0 {
				add := func(value any) {
					u, _ := value.(string)
					u = strings.TrimPrefix(strings.TrimSpace(u), "@")
					if !usernameAlias.MatchString(u) {
						return
					}
					u = strings.ToLower(u)
					if prev, exists := out[u]; exists && prev != id {
						out[u] = 0
					} else {
						out[u] = id
					}
				}
				add(v["username"])
				if aliases, ok := v["active_usernames"].([]any); ok {
					for _, a := range aliases {
						add(a)
					}
				}
			}
			return
		}
		for key, child := range v {
			if key == "channels" || key == "peers" {
				collectPeerEntries(child, out, key == "channels")
			}
		}
	case []any:
		for _, item := range v {
			collectPeerEntries(item, out, legacyChannels)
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
