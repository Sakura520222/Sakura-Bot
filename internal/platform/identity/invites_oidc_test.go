// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package identity

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func openFullIdentityTestDB(t *testing.T) *Service {
	t.Helper()
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	stmts := []string{
		`CREATE TABLE tenants (
			id TEXT PRIMARY KEY,
			slug TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			default_locale TEXT NOT NULL DEFAULT 'zh-CN',
			timezone TEXT NOT NULL DEFAULT 'UTC',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE communities (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			slug TEXT NOT NULL,
			name TEXT NOT NULL,
			locale TEXT NOT NULL DEFAULT 'zh-CN',
			telegram_admin_sync_policy TEXT NOT NULL DEFAULT 'sync_moderator',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE platform_users (
			id TEXT PRIMARY KEY,
			username TEXT NOT NULL UNIQUE,
			display_name TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			locale TEXT NOT NULL DEFAULT 'zh-CN',
			timezone TEXT NOT NULL DEFAULT 'UTC',
			is_platform_owner BOOLEAN NOT NULL DEFAULT FALSE,
			mfa_enabled BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE user_identities (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			provider TEXT NOT NULL,
			subject TEXT NOT NULL,
			secret_hash TEXT NOT NULL DEFAULT '',
			metadata TEXT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			UNIQUE(provider, subject)
		)`,
		`CREATE TABLE auth_sessions (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			tenant_id TEXT NOT NULL,
			access_hash TEXT NOT NULL UNIQUE,
			refresh_hash TEXT NOT NULL UNIQUE,
			csrf_token TEXT NOT NULL,
			client_ip TEXT NOT NULL DEFAULT '',
			user_agent TEXT NOT NULL DEFAULT '',
			access_until TEXT NOT NULL,
			refresh_until TEXT NOT NULL,
			revoked_at TEXT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE tenant_members (
			tenant_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			role TEXT NOT NULL DEFAULT 'member',
			status TEXT NOT NULL DEFAULT 'active',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, user_id)
		)`,
		`CREATE TABLE invite_codes (
			code TEXT PRIMARY KEY,
			created_by TEXT NULL,
			max_uses INTEGER NOT NULL DEFAULT 1,
			used_count INTEGER NOT NULL DEFAULT 0,
			expires_at TEXT NULL,
			disabled BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TEXT NOT NULL
		)`,
		`INSERT INTO tenants (id, slug, name, status, default_locale, timezone, created_at, updated_at)
		 VALUES ('00000000000070008000000000000001', 'default', 'Default', 'active', 'zh-CN', 'UTC', '2026-01-01 00:00:00', '2026-01-01 00:00:00')`,
	}
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("初始化测试表失败: %v\nSQL: %s", err, s)
		}
	}
	return NewService(database.NewPlatformDB(raw), database.DialectSQLite)
}

func TestInviteRegistrationAndSessionRefresh(t *testing.T) {
	ctx := context.Background()
	svc := openFullIdentityTestDB(t)

	// 1. 签发单次邀请码并注册独立租户。
	inv, err := svc.CreateInviteCode(ctx, "owner-1", "BETA-2026", 1, time.Hour)
	if err != nil {
		t.Fatalf("CreateInviteCode 失败: %v", err)
	}
	if inv.Code != "BETA-2026" || inv.MaxUses != 1 {
		t.Fatalf("邀请码元数据不符: %+v", inv)
	}

	sess1, err := svc.RegisterWithInvite(ctx, "BETA-2026", "alice", "Alice", "StrongPass!2026", "Alice Club", "en-US", "10.0.0.1", "test-agent")
	if err != nil {
		t.Fatalf("RegisterWithInvite 失败: %v", err)
	}
	if sess1.Principal.TenantID == "" || sess1.Principal.TenantID == tenant.DefaultTenantID {
		t.Fatalf("新注册内测用户应拥有独立租户，got=%s", sess1.Principal.TenantID)
	}
	if sess1.Principal.IsPlatformOwner {
		t.Fatalf("邀请注册用户不得获得 platform_owner 权限")
	}

	// 2. 用尽的邀请码不可再次使用。
	if _, err := svc.RegisterWithInvite(ctx, "BETA-2026", "bob", "Bob", "StrongPass!2026", "Bob Club", "zh-CN", "10.0.0.2", "test-agent"); !errors.Is(err, ErrInvalidInviteCode) {
		t.Fatalf("已用尽邀请码应返回 ErrInvalidInviteCode，got=%v", err)
	}

	// 3. Refresh Token 轮换：旧会话立即吊销，新会话生效，重放旧 Refresh 失败。
	sess2, err := svc.RefreshSession(ctx, sess1.RefreshToken, "10.0.0.1", "test-agent-v2")
	if err != nil {
		t.Fatalf("RefreshSession 失败: %v", err)
	}
	if sess2.AccessToken == sess1.AccessToken || sess2.RefreshToken == sess1.RefreshToken {
		t.Fatalf("轮换后的令牌必须为新值")
	}
	if _, err := svc.VerifyAccessSession(ctx, sess1.AccessToken); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("轮换后旧 AccessToken 应已吊销，got=%v", err)
	}
	if _, err := svc.RefreshSession(ctx, sess1.RefreshToken, "10.0.0.1", "replay"); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("重放旧 RefreshToken 必须被拒绝，got=%v", err)
	}
	p2, err := svc.VerifyAccessSession(ctx, sess2.AccessToken)
	if err != nil || p2.TenantID != sess1.Principal.TenantID {
		t.Fatalf("新 AccessToken 应有效且保持租户上下文: p=%+v err=%v", p2, err)
	}
}

func TestTelegramOIDCUnification(t *testing.T) {
	ctx := context.Background()
	svc := openFullIdentityTestDB(t)

	p1, err := svc.UpsertTelegramOIDCUser(ctx, TelegramOIDCProfile{
		TelegramID:      6826794184,
		Username:        "Let_MoonLet",
		DisplayName:     "Cherry",
		IsPlatformOwner: true,
		Locale:          "zh-CN",
	})
	if err != nil {
		t.Fatalf("首次 UpsertTelegramOIDCUser 失败: %v", err)
	}
	if !p1.IsPlatformOwner || p1.UserID == "" {
		t.Fatalf("OIDC 用户信息不符: %+v", p1)
	}

	// 二次登录应幂等复用同一 platform_user ID 并更新显示名。
	p2, err := svc.UpsertTelegramOIDCUser(ctx, TelegramOIDCProfile{
		TelegramID:      6826794184,
		Username:        "Let_MoonLet",
		DisplayName:     "Cherry Updated",
		IsPlatformOwner: true,
	})
	if err != nil {
		t.Fatalf("二次 UpsertTelegramOIDCUser 失败: %v", err)
	}
	if p2.UserID != p1.UserID || p2.DisplayName != "Cherry Updated" {
		t.Fatalf("应复用同一 platform_user 并更新名称: p1=%+v p2=%+v", p1, p2)
	}

	sess, err := svc.IssueSessionForPrincipal(ctx, *p2, "127.0.0.1", "wiki-oidc")
	if err != nil {
		t.Fatalf("IssueSessionForPrincipal 失败: %v", err)
	}
	verified, err := svc.VerifyAccessSession(ctx, sess.AccessToken)
	if err != nil || verified.UserID != p1.UserID {
		t.Fatalf("OIDC 签发的平台会话校验失败: verified=%+v err=%v", verified, err)
	}
}
