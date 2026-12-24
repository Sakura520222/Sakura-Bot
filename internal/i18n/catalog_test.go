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
	"testing"
)

func TestValidateLocaleCatalogsCompletenessAndPlaceholders(t *testing.T) {
	if issues := ValidateLocaleCatalogs(); len(issues) > 0 {
		t.Fatalf("多语言词典 CI 完整性校验未通过:\n%v", issues)
	}
}

func TestDualLocaleResolutionChains(t *testing.T) {
	// 1. 私聊/WebUI 场景：用户显式偏好 > 客户端语言 > 租户默认 > 平台默认。
	if got := ResolvePersonalLocale("ja-JP", "en-US,en;q=0.9", "zh-CN", "en-US"); got != LangJaJP {
		t.Fatalf("用户偏好应优先: got=%s", got)
	}
	if got := ResolvePersonalLocale("", "zh-Hant-TW,zh;q=0.9", "en-US", "zh-CN"); got != LangZhTW {
		t.Fatalf("客户端 Accept-Language 应次优先: got=%s", got)
	}
	if got := ResolvePersonalLocale("", "fr-FR", "en-US", "zh-CN"); got != LangEnUS {
		t.Fatalf("客户端语言不支持时应回退租户默认: got=%s", got)
	}

	// 2. 群聊公开/公共 Wiki 场景：仅社区默认 > 租户默认 > 平台默认，不受个人偏好干扰。
	if got := ResolveGroupLocale("zh-TW", "en-US", "zh-CN"); got != LangZhTW {
		t.Fatalf("社区语言应优先: got=%s", got)
	}
	if got := ResolveGroupLocale("", "ja-JP", "zh-CN"); got != LangJaJP {
		t.Fatalf("社区未设时回退租户默认: got=%s", got)
	}
}

func TestContextDrivenMultiLocaleText(t *testing.T) {
	ctxZH := WithPersonalLocale(context.Background(), LangZhCN, "", "", "")
	ctxEN := WithPersonalLocale(context.Background(), LangEnUS, "", "", "")
	ctxTW := WithPersonalLocale(context.Background(), LangZhTW, "", "", "")
	ctxJA := WithPersonalLocale(context.Background(), LangJaJP, "", "", "")

	args := map[string]string{"version": "3"}
	if got := Text(ctxZH, "platform.error.config_conflict", args); got != "配置版本冲突，请刷新后重试（当前版本 v3）" {
		t.Fatalf("zh-CN 翻译不符: %q", got)
	}
	if got := Text(ctxEN, "platform.error.config_conflict", args); got != "Configuration version conflict, please reload (current v3)" {
		t.Fatalf("en-US 翻译不符: %q", got)
	}
	if got := Text(ctxTW, "platform.error.config_conflict", args); got != "設定版本衝突，請重新整理後重試（目前版本 v3）" {
		t.Fatalf("zh-TW 翻译不符: %q", got)
	}
	if got := Text(ctxJA, "platform.error.config_conflict", args); got != "設定バージョンの競合が発生しました。再読み込みしてください（現在 v3）" {
		t.Fatalf("ja-JP 翻译不符: %q", got)
	}
}
