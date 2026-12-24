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
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestParseAndNormalizeTelegramChatID(t *testing.T) {
	cases := []struct {
		in     string
		wantID int64
		wantOK bool
	}{
		{"-1001234567890", -1001234567890, true},
		{"-987654321", -987654321, true},
		{"1", -1000000000001, true},
		{"123456789", -1000123456789, true},
		{"12345678901", -1012345678901, true},
		{"997852516353", 0, false},
		{"3000000000000", -4000000000000, true},
		{"-2000000000000", 0, false},
		{"9223372036854775807", 0, false},
		{"https://t.me/+1234567", 0, false},
		{"1234567890", -1001234567890, true},
		{"https://t.me/c/1234567890/55", -1001234567890, true},
		{"https://t.me/-1001234567890/", -1001234567890, true},
		{"@sakura_news", 0, false},
		{"https://t.me/sakura_news", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		got, ok := ParseTelegramChatID(tc.in)
		if ok != tc.wantOK || got != tc.wantID {
			t.Fatalf("ParseTelegramChatID(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.wantID, tc.wantOK)
		}
	}

	if got := ExtractUsernameAlias("https://www.t.me/Sakura_News/123"); got != "sakura_news" {
		t.Fatalf("ExtractUsernameAlias 失败: %q", got)
	}
	if got := ExtractUsernameAlias("https://t.me/c/123456/1"); got != "" {
		t.Fatalf("私有频道链接不应提取为用户名: %q", got)
	}
}

func TestNormalizeLegacyChannelsWithPeersFile(t *testing.T) {
	dir := t.TempDir()
	peersPath := filepath.Join(dir, "bot.peers.json")
	content := `{"channels":[{"id":1987654321,"username":"SakuraNews"}]}`
	if err := os.WriteFile(peersPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	lookup, err := LoadPeerLookupFromFile(peersPath)
	if err != nil {
		t.Fatalf("加载 peers 文件失败: %v", err)
	}

	results := NormalizeLegacyChannels([]string{
		"https://t.me/SakuraNews",
		"1234567890",
		"https://t.me/unknown_channel",
	}, lookup)
	if len(results) != 3 {
		t.Fatalf("结果条数不符: %+v", results)
	}
	if !results[0].Resolved || results[0].TelegramChatID != -1001987654321 || results[0].Source != "peer_cache" {
		t.Fatalf("peers 缓存解析不符: %+v", results[0])
	}
	if !results[1].Resolved || results[1].TelegramChatID != -1001234567890 || results[1].Source != "direct_id" {
		t.Fatalf("直接 ID 解析不符: %+v", results[1])
	}
	if results[2].Resolved || results[2].UsernameAlias != "unknown_channel" {
		t.Fatalf("未知用户名应保持 unresolved: %+v", results[2])
	}
}

func TestTenantContextFailClosed(t *testing.T) {
	if _, err := RequireTenantID(context.Background()); err != ErrMissingTenantContext {
		t.Fatalf("空上下文应 Fail-Closed，实际 %v", err)
	}
	ctx := WithContext(context.Background(), DefaultSelfHostedContext("owner", "zh-CN"))
	tc, err := RequireContext(ctx)
	if err != nil || tc.TenantID != DefaultTenantID || !tc.HasRole(RoleTenantOwner) {
		t.Fatalf("默认上下文异常: tc=%+v err=%v", tc, err)
	}
}
