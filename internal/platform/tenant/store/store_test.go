// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestP0MigrationsValidateCleanly(t *testing.T) {
	runner, err := database.NewMigrationRunner(P0Migrations()...)
	if err != nil {
		t.Fatalf("P0 迁移定义未通过安全与版本校验: %v", err)
	}
	if runner == nil {
		t.Fatal("runner 不应为 nil")
	}
}

func TestTwoTenantIsolationAndAntiSquatting(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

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
		if _, err := db.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}

	repo := NewRepository(database.NewPlatformDB(db))
	ctx := context.Background()

	tenantA, commA, err := repo.CreateTenant(ctx, "alpha", "Alpha Team", "zh-CN", "Asia/Shanghai")
	if err != nil {
		t.Fatalf("创建租户 A 失败: %v", err)
	}
	tenantB, commB, err := repo.CreateTenant(ctx, "beta", "Beta Team", "en-US", "UTC")
	if err != nil {
		t.Fatalf("创建租户 B 失败: %v", err)
	}

	ctxA := tenant.WithContext(ctx, tenant.Context{TenantID: tenantA.ID, CommunityID: commA.ID, Roles: []string{tenant.RoleTenantOwner}})
	ctxB := tenant.WithContext(ctx, tenant.Context{TenantID: tenantB.ID, CommunityID: commB.ID, Roles: []string{tenant.RoleTenantOwner}})

	chatA, err := repo.BindManagedChat(ctxA, commA.ID, 1555666777, tenant.ChatTypeChannel, "Alpha Channel", "@AlphaChan")
	if err != nil {
		t.Fatalf("租户 A 绑定频道失败: %v", err)
	}
	if chatA.TelegramChatID != -1001555666777 {
		t.Fatalf("未归一化为带符号 BIGINT: %d", chatA.TelegramChatID)
	}

	if _, err := repo.BindManagedChat(ctxB, commB.ID, -1001555666777, tenant.ChatTypeChannel, "Hijack", ""); !errors.Is(err, ErrChatAlreadyBound) {
		t.Fatalf("租户 B 抢注同频道应被拒绝，实际 err=%v", err)
	}
	if _, err := repo.BindManagedChat(ctxB, commA.ID, -100999888777, tenant.ChatTypeChannel, "Cross", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("跨租户 community_id 绑定应返回 ErrNotFound，实际 err=%v", err)
	}
	if _, err := repo.GetManagedChat(ctxB, chatA.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("跨租户 GetManagedChat 应返回 ErrNotFound，实际 err=%v", err)
	}

	listA, err := repo.ListManagedChats(ctxA)
	if err != nil || len(listA) != 1 {
		t.Fatalf("租户 A 列表异常: len=%d err=%v", len(listA), err)
	}
	listB, err := repo.ListManagedChats(ctxB)
	if err != nil || len(listB) != 0 {
		t.Fatalf("租户 B 不应看到租户 A 频道: len=%d err=%v", len(listB), err)
	}

	owner, err := repo.ResolveChatOwner(ctx, -1001555666777)
	if err != nil || owner.TenantID != tenantA.ID {
		t.Fatalf("平台路由解析失败: owner=%+v err=%v", owner, err)
	}
}
