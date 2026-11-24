// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func openTestDB(t *testing.T) *database.PlatformDB {
	t.Helper()
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = raw.Close() })

	for _, ddl := range []string{
		`CREATE TABLE tenants (
			id TEXT PRIMARY KEY, slug TEXT UNIQUE NOT NULL, name TEXT NOT NULL,
			status TEXT NOT NULL, default_locale TEXT NOT NULL, timezone TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE communities (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, slug TEXT NOT NULL,
			name TEXT NOT NULL, locale TEXT NOT NULL, telegram_admin_sync_policy TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(tenant_id, slug)
		)`,
		`CREATE TABLE managed_chats (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, community_id TEXT NOT NULL,
			telegram_chat_id INTEGER NOT NULL UNIQUE, chat_type TEXT NOT NULL,
			title TEXT NOT NULL, username TEXT NULL, enabled INTEGER NOT NULL,
			verified_at TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
	} {
		if _, err := raw.Exec(ddl); err != nil {
			t.Fatalf("初始化测试表失败: %v", err)
		}
	}
	return database.NewPlatformDB(raw)
}

type stubBindVerifier struct {
	userStatus rbac.TelegramMemberStatus
	botReady   bool
}

func (s stubBindVerifier) VerifyUserAndBot(_ context.Context, _ int64, _ int64) (rbac.TelegramMemberStatus, bool, error) {
	return s.userStatus, s.botReady, nil
}

func TestBotFirstOnboardingAntiHijack(t *testing.T) {
	platformDB := openTestDB(t)
	repo := NewRepository(platformDB)
	// 使用内存回退会话存储验证完整绑定状态机。
	sessStore := sessions.NewStore(nil, database.DialectSQLite)
	onboarding := NewOnboardingService(repo, sessStore)

	ctx := context.Background()
	tenantA, commA, err := repo.CreateTenant(ctx, "alpha", "Alpha", "zh-CN", "UTC")
	if err != nil {
		t.Fatalf("CreateTenant A 失败: %v", err)
	}
	tenantB, commB, err := repo.CreateTenant(ctx, "beta", "Beta", "en-US", "UTC")
	if err != nil {
		t.Fatalf("CreateTenant B 失败: %v", err)
	}

	ctxA := tenant.WithContext(ctx, tenant.Context{TenantID: tenantA.ID, CommunityID: commA.ID, ActorID: "owner-a"})
	ctxB := tenant.WithContext(ctx, tenant.Context{TenantID: tenantB.ID, CommunityID: commB.ID, ActorID: "owner-b"})

	// 1. 非群管尝试绑定必须被拦截。
	ch1, err := onboarding.CreateBindChallenge(ctxA, commA.ID, "owner-a", 0, "SakuraMainBot")
	if err != nil {
		t.Fatalf("CreateBindChallenge 失败: %v", err)
	}
	if !strings.Contains(ch1.GroupDeepLink, "startgroup=bind_") || !strings.Contains(ch1.ChannelDeepLink, "startchannel=bind_") {
		t.Fatalf("Deep Link 格式不正确: %+v", ch1)
	}
	if _, err := onboarding.VerifyAndBindChat(
		ctxA, ch1.Token, 1125107539, tenant.ChatTypeChannel, "Tech Channel", "@tech", 5001,
		stubBindVerifier{userStatus: rbac.TelegramMemberStatus{Status: "member"}, botReady: true},
	); !errors.Is(err, ErrNotChatAdmin) {
		t.Fatalf("普通群员不得绑定频道，got=%v", err)
	}

	// 2. 一次性令牌消费后不可重放。
	if _, err := onboarding.VerifyAndBindChat(
		ctxA, ch1.Token, 1125107539, tenant.ChatTypeChannel, "Tech Channel", "@tech", 5001,
		stubBindVerifier{userStatus: rbac.TelegramMemberStatus{Status: "creator"}, botReady: true},
	); !errors.Is(err, ErrInvalidBindChallenge) {
		t.Fatalf("已消费的 Challenge 重放必须失败，got=%v", err)
	}

	// 3. 合法群主 + Bot 已就绪：绑定成功，且自动规范化 -100 前缀。
	ch2, err := onboarding.CreateBindChallenge(ctxA, commA.ID, "owner-a", 5001, "SakuraMainBot")
	if err != nil {
		t.Fatalf("CreateBindChallenge 2 失败: %v", err)
	}
	mc, err := onboarding.VerifyAndBindChat(
		ctxA, "bind_"+ch2.Token, 1125107539, tenant.ChatTypeChannel, "Tech Channel", "@tech", 5001,
		stubBindVerifier{userStatus: rbac.TelegramMemberStatus{Status: "creator"}, botReady: true},
	)
	if err != nil {
		t.Fatalf("合法群主绑定失败: %v", err)
	}
	if mc.TelegramChatID != -1001125107539 {
		t.Fatalf("应规范化为 -1001125107539，got=%d", mc.TelegramChatID)
	}

	// 4. 租户 B 试图抢注同一个频道（即使在 Telegram 侧也是管理员）必须触发 ErrChatAlreadyBound！
	chB, err := onboarding.CreateBindChallenge(ctxB, commB.ID, "owner-b", 0, "SakuraMainBot")
	if err != nil {
		t.Fatalf("CreateBindChallenge B 失败: %v", err)
	}
	if _, err := onboarding.VerifyAndBindChat(
		ctxB, chB.Token, -1001125107539, tenant.ChatTypeChannel, "Hijack", "@tech", 6001,
		stubBindVerifier{userStatus: rbac.TelegramMemberStatus{Status: "administrator", CanManageChat: true}, botReady: true},
	); !errors.Is(err, ErrChatAlreadyBound) {
		t.Fatalf("跨租户抢注必须触发 ErrChatAlreadyBound，got=%v", err)
	}
}
