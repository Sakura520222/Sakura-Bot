// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package crypto

import (
	"errors"
	"testing"
)

func TestEnvelopeEncryptDecryptAADAndRotation(t *testing.T) {
	ring1, err := ParseKEKFromEnv("v1:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("解析 KEK v1 失败: %v", err)
	}

	scopeA := AADScope{TenantID: "tenant_a", ResourceType: "byok_api_key", ResourceID: "cred_1"}
	scopeB := AADScope{TenantID: "tenant_b", ResourceType: "byok_api_key", ResourceID: "cred_1"}

	env, err := ring1.Encrypt([]byte("sk-live-secret-token"), scopeA)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if env.KeyVersion != "v1" {
		t.Fatalf("key_version 应为 v1，实际 %q", env.KeyVersion)
	}

	plain, err := ring1.Decrypt(env, scopeA)
	if err != nil || string(plain) != "sk-live-secret-token" {
		t.Fatalf("解密不符: plain=%q err=%v", string(plain), err)
	}

	// 跨租户重放必须被 AAD 密码学校验拦截！
	if _, err := ring1.Decrypt(env, scopeB); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("跨租户 AAD 篡改应被拦截，实际 err=%v", err)
	}

	// 无停机主密钥轮换：v2 成为活跃版本，v1 保留解密历史密文，Rewrap 升级到 v2。
	ring2, err := ParseKEKFromEnv("v2:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210,v1:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("解析轮换 KEK 失败: %v", err)
	}
	if ring2.ActiveVersion() != "v2" {
		t.Fatalf("活跃版本应为 v2，实际 %q", ring2.ActiveVersion())
	}
	if plain2, err := ring2.Decrypt(env, scopeA); err != nil || string(plain2) != "sk-live-secret-token" {
		t.Fatalf("v2 密钥环应可解密旧 v1 密文: %q %v", string(plain2), err)
	}
	rewrapped, err := ring2.Rewrap(env, scopeA)
	if err != nil || rewrapped.KeyVersion != "v2" {
		t.Fatalf("Rewrap 升级 v2 失败: env=%+v err=%v", rewrapped, err)
	}
	if plain3, err := ring2.Decrypt(rewrapped, scopeA); err != nil || string(plain3) != "sk-live-secret-token" {
		t.Fatalf("Rewrap 后解密失败: %q %v", string(plain3), err)
	}
}
