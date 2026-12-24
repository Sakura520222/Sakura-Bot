// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package ratelimit

import (
	"testing"
	"time"
)

func TestNoisyNeighborIsolationAndSafetyReserve(t *testing.T) {
	cfg := DefaultConfig()
	cfg.GlobalRatePerSec = 10
	cfg.GlobalBurst = 10
	cfg.SafetyReserveRatio = 0.30 // 留 3 个全局安全令牌给 P0/P1
	cfg.TenantFairShareRatio = 0.20
	cfg.TenantBurst = 4
	cfg.ChatBurst = 20

	limiter := NewSharedBotLimiter(cfg)
	now := time.Now().UTC()

	// 噪声租户 A 狂发 P3 后台转发，只能消耗其公平配额内且保留安全余量。
	allowedA := 0
	for i := 0; i < 20; i++ {
		if d := limiter.AllowAt("main_bot", "tenant_a", -1001001, PriorityBackground, now); d.Allowed {
			allowedA++
		}
	}
	if allowedA == 0 || allowedA >= 10 {
		t.Fatalf("租户 A 后台洪峰应被公平桶限流，实际放行 %d", allowedA)
	}

	// 与此同时，租户 B 的 P0 Guard 安全封禁与 P1 交互命令必须立即放行，不受租户 A 影响！
	if d := limiter.AllowAt("main_bot", "tenant_b", -1002002, PrioritySafety, now); !d.Allowed {
		t.Fatalf("租户 B 的 P0 Guard 操作被噪声租户阻塞: %+v", d)
	}
	if d := limiter.AllowAt("main_bot", "tenant_b", -1002002, PriorityInteractive, now); !d.Allowed {
		t.Fatalf("租户 B 的 P1 交互命令被噪声租户阻塞: %+v", d)
	}

	// FloodWait 仅冷却受影响 Chat，不影响其他 Chat。
	limiter.RecordFloodWait("main_bot", -1002002, 5*time.Second, now)
	if d := limiter.AllowAt("main_bot", "tenant_b", -1002002, PrioritySafety, now.Add(time.Second)); d.Allowed || d.Reason != "telegram_flood_wait" {
		t.Fatalf("冷却期内应拒绝 -1002002: %+v", d)
	}
	if d := limiter.AllowAt("main_bot", "tenant_b", -1002003, PrioritySafety, now.Add(time.Second)); !d.Allowed {
		t.Fatalf("无关群 -1002003 不应被单群 FloodWait 波及: %+v", d)
	}
}
