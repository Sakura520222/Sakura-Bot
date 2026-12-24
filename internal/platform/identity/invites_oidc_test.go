// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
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

	p1, err := svc.ResolveTelegramLogin(ctx, TelegramOIDCProfile{
		TelegramID:      6826794184,
		Subject:         "telegram-subject",
		Username:        "Let_MoonLet",
		DisplayName:     "Cherry",
		IsPlatformOwner: true,
		Locale:          "zh-CN",
	}, "")
	if err != nil {
		t.Fatalf("首次 UpsertTelegramOIDCUser 失败: %v", err)
	}
	if !p1.IsPlatformOwner || p1.UserID == "" {
		t.Fatalf("OIDC 用户信息不符: %+v", p1)
	}

	// 二次登录应幂等复用同一 platform_user ID 并更新显示名。
	p2, err := svc.ResolveTelegramLogin(ctx, TelegramOIDCProfile{
		TelegramID:      6826794184,
		Subject:         "telegram-subject",
		Username:        "Let_MoonLet",
		DisplayName:     "Cherry Updated",
		IsPlatformOwner: true,
	}, "")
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

func TestTelegramInvitesCreatePrivateTenantAndReplay(t *testing.T) {
	ctx := context.Background()
	svc := openFullIdentityTestDB(t)
	profile := TelegramOIDCProfile{TelegramID: 123456, Subject: "sub-123456", DisplayName: "Reader"}
	if _, err := svc.ResolveTelegramLogin(ctx, profile, ""); !errors.Is(err, ErrInvalidInviteCode) {
		t.Fatalf("first login without invitation: %v", err)
	}
	if _, err := svc.CreateInviteCode(ctx, "", "INVITE-OIDC", 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	p, err := svc.ResolveTelegramLogin(ctx, profile, "INVITE-OIDC")
	if err != nil || p.IsPlatformOwner || p.TenantID == tenant.DefaultTenantID || p.Roles[0] != tenant.RoleTenantOwner {
		t.Fatalf("wrong initial principal: %+v %v", p, err)
	}
	again, err := svc.ResolveTelegramLogin(ctx, profile, "")
	if err != nil || again.UserID != p.UserID || again.TenantID != p.TenantID {
		t.Fatalf("returning login: %+v %v", again, err)
	}
	var count int
	if err := svc.platform.Raw().QueryRow(`SELECT COUNT(*) FROM communities WHERE tenant_id=?`, p.TenantID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("community count %d: %v", count, err)
	}
	profile.Subject = "changed-sub"
	if _, err := svc.ResolveTelegramLogin(ctx, profile, ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("changed subject: %v", err)
	}
	profile.Subject = "sub-654321"
	profile.TelegramID = 654321
	if _, err := svc.ResolveTelegramLogin(ctx, profile, "INVITE-OIDC"); !errors.Is(err, ErrInvalidInviteCode) {
		t.Fatalf("used invite: %v", err)
	}
}

func TestLocalTelegramLinkPreservesOwnershipAndOriginalSession(t *testing.T) {
	ctx := context.Background()
	svc := openFullIdentityTestDB(t)
	_, err := svc.CreateInviteCode(ctx, "", "LOCAL-LINK", 2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	first, err := svc.RegisterWithInvite(ctx, "LOCAL-LINK", "first", "First", "StrongPassword123", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.RegisterWithInvite(ctx, "LOCAL-LINK", "second", "Second", "StrongPassword456", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	tg := TelegramOIDCProfile{TelegramID: 123, Subject: "subject-123", DisplayName: "Telegram profile"}
	if err := svc.LinkTelegram(ctx, first.SessionID, second.AccessToken, tg); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("different session: %v", err)
	}
	if err := svc.LinkTelegram(ctx, first.SessionID, first.AccessToken, tg); err != nil {
		t.Fatal(err)
	}
	if err := svc.LinkTelegram(ctx, second.SessionID, second.AccessToken, tg); !errors.Is(err, ErrTelegramAlreadyLinked) {
		t.Fatalf("other tenant: %v", err)
	}
	p, err := svc.ResolveTelegramLogin(ctx, tg, "")
	if err != nil || p.UserID != first.Principal.UserID || p.TenantID != first.Principal.TenantID || p.DisplayName != "First" || p.IsPlatformOwner {
		t.Fatalf("linked login: %+v %v", p, err)
	}
	tg.TelegramID = 456
	tg.Subject = "subject-456"
	if err := svc.LinkTelegram(ctx, first.SessionID, first.AccessToken, tg); !errors.Is(err, ErrTelegramAlreadyLinked) {
		t.Fatalf("second identity: %v", err)
	}
	if err := svc.RevokeAccessSession(ctx, second.AccessToken); err != nil {
		t.Fatal(err)
	}
	if err := svc.LinkTelegram(ctx, second.SessionID, second.AccessToken, tg); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("revoked session: %v", err)
	}
}

func TestLegacyTelegramReaderNeedsInvitation(t *testing.T) {
	ctx := context.Background()
	svc := openFullIdentityTestDB(t)
	raw := svc.platform.Raw()
	old := "legacy-reader"
	_, err := raw.Exec(`INSERT INTO platform_users(id,username,display_name,created_at,updated_at) VALUES(?, 'tg_456', 'Reader', '2026-01-01', '2026-01-01')`, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO user_identities(id,user_id,provider,subject,created_at,updated_at) VALUES('identity',?,?,'456','2026-01-01','2026-01-01')`, old, ProviderTelegramOIDC); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO tenant_members (tenant_id,user_id,role,created_at,updated_at) VALUES(?,?,?,'2026-01-01','2026-01-01')`, tenant.DefaultTenantID, old, tenant.RoleAnalyst); err != nil {
		t.Fatal(err)
	}
	profile := TelegramOIDCProfile{TelegramID: 456, Subject: "reader-subject"}
	if _, err := svc.ResolveTelegramLogin(ctx, profile, ""); !errors.Is(err, ErrInvalidInviteCode) {
		t.Fatal(err)
	}
	if _, err := svc.CreateInviteCode(ctx, "", "LEGACY-OIDC", 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	p, err := svc.ResolveTelegramLogin(ctx, profile, "LEGACY-OIDC")
	if err != nil || p.UserID != old || p.TenantID == tenant.DefaultTenantID {
		t.Fatalf("legacy migration: %+v %v", p, err)
	}
	if _, _, err := svc.resolveMembership(ctx, old, tenant.DefaultTenantID); !errors.Is(err, ErrNoTenantMembership) {
		t.Fatalf("unexpected default membership: %v", err)
	}
}
