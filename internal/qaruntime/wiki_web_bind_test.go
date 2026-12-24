// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package qaruntime

import (
	"context"
	"testing"
)

// TestWikiWebBindGuardRequiresDedicatedSecret 锁定内部助手桥接的监听边界：
//   - 回环地址是自部署默认，允许使用由 QA Bot Token 回退派生的密钥；
//   - 非回环地址意味着桥接对容器网络或宿主机开放，必须配置独立的 INTERNAL_SERVICE_SECRET；
//   - 公网地址无论如何都不得监听。
func TestWikiWebBindGuardRequiresDedicatedSecret(t *testing.T) {
	// 1. 回环地址：无论密钥来源都允许。
	for _, dedicated := range []bool{false, true} {
		if _, _, err := validateWikiWebBind("127.0.0.1:8091", dedicated); err != nil {
			t.Fatalf("回环绑定（独立密钥=%v）应被允许: %v", dedicated, err)
		}
	}

	// 2. 非回环地址 + 由 Bot Token 回退派生的密钥：必须拒绝。
	for _, address := range []string{"0.0.0.0:8091", "172.18.0.5:8091", "10.0.0.4:8091", "192.168.1.20:8091", "wiki-assistant:8091"} {
		if _, _, err := validateWikiWebBind(address, false); err == nil {
			t.Fatalf("非回环地址 %s 在缺少独立 INTERNAL_SERVICE_SECRET 时不得监听", address)
		}
	}

	// 3. 非回环的内网/容器地址或容器服务名 + 独立密钥：允许。
	for _, address := range []string{"0.0.0.0:8091", "172.18.0.5:8091", "10.0.0.4:8091", "wiki-assistant:8091"} {
		host, port, err := validateWikiWebBind(address, true)
		if err != nil || host == "" || port != "8091" {
			t.Fatalf("内网地址 %s 配置独立密钥后应被允许: host=%q port=%q err=%v", address, host, port, err)
		}
	}

	// 4. 公网地址：即使配置了独立密钥也必须拒绝。
	for _, address := range []string{"203.0.113.10:8091", "8.8.8.8:8091", "[2001:db8::1]:8091"} {
		if _, _, err := validateWikiWebBind(address, true); err == nil {
			t.Fatalf("公网地址 %s 不得作为内部桥接的监听地址", address)
		}
	}

	// 5. 非法地址格式直接报错，而不是意外监听到默认地址。
	for _, address := range []string{"0.0.0.0", "8091", "", "   "} {
		if _, _, err := validateWikiWebBind(address, true); err == nil {
			t.Fatalf("无效监听地址 %q 应被拒绝", address)
		}
	}
}

// TestWikiWebStartsOnlyWithinBindGuard 确认启动入口确实经过地址校验：
// 校验不通过的配置不会创建任何监听，通过校验的配置可以正常启停。
func TestWikiWebStartsOnlyWithinBindGuard(t *testing.T) {
	ctx := context.Background()

	if closeFn, err := startWikiWeb(ctx, "0.0.0.0:0", "derived-from-bot-token", false, &wikiWeb{}); err == nil {
		closeFn()
		t.Fatalf("缺少独立 INTERNAL_SERVICE_SECRET 时不得在 0.0.0.0 上启动桥接")
	}

	closeFn, err := startWikiWeb(ctx, "127.0.0.1:0", "derived-from-bot-token", false, &wikiWeb{})
	if err != nil {
		t.Fatalf("回环默认配置应可启动: %v", err)
	}
	closeFn()
}
