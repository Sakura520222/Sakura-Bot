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
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func setupIdentityTestDB(t *testing.T) *Service {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	for _, ddl := range []string{
		`CREATE TABLE tenants (id TEXT PRIMARY KEY, status TEXT NOT NULL)`,
		`CREATE TABLE platform_users (
			id TEXT PRIMARY KEY, username TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL,
			status TEXT NOT NULL, locale TEXT NOT NULL, timezone TEXT NOT NULL,
			is_platform_owner INTEGER NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE user_identities (
			id TEXT PRIMARY KEY, user_id TEXT NOT NULL, provider TEXT NOT NULL,
			subject TEXT NOT NULL, secret_hash TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(provider, subject)
		)`,
		`CREATE TABLE auth_sessions (
			id TEXT PRIMARY KEY, user_id TEXT NOT NULL, tenant_id TEXT NOT NULL,
			access_hash TEXT NOT NULL UNIQUE, refresh_hash TEXT NOT NULL UNIQUE,
			csrf_token TEXT NOT NULL, client_ip TEXT NOT NULL, user_agent TEXT NOT NULL,
			access_until TEXT NOT NULL, refresh_until TEXT NOT NULL, revoked_at TEXT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE tenant_members (
			tenant_id TEXT NOT NULL, user_id TEXT NOT NULL, role TEXT NOT NULL,
			status TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, user_id)
		)`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO tenants(id,status) VALUES(?,'active')", tenant.DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	return NewService(database.NewPlatformDB(db), database.DialectSQLite)
}

func TestArgon2idPasswordHashAndVerify(t *testing.T) {
	if _, err := HashPassword("short"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("短密码应被拦截，实际 %v", err)
	}
	h, err := HashPassword("SuperSecret!2026")
	if err != nil {
		t.Fatalf("哈希失败: %v", err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$") {
		t.Fatalf("PHC 格式不符: %q", h)
	}
	ok, err := VerifyPassword("SuperSecret!2026", h)
	if err != nil || !ok {
		t.Fatalf("正确密码应验证通过: ok=%v err=%v", ok, err)
	}
	ok, err = VerifyPassword("wrong-password", h)
	if err != nil || ok {
		t.Fatalf("错误密码不应通过: ok=%v err=%v", ok, err)
	}
}

func TestLocalAdminSetupLoginVerifyAndRevoke(t *testing.T) {
	svc := setupIdentityTestDB(t)
	ctx := context.Background()

	has, err := svc.HasLocalAdmin(ctx)
	if err != nil || has {
		t.Fatalf("初始状态不应存在本地管理员: has=%v err=%v", has, err)
	}

	p, err := svc.SetupLocalAdmin(ctx, "firefly", "Firefly", "StrongPass!2026")
	if err != nil || !p.IsPlatformOwner {
		t.Fatalf("首次引导创建管理员失败: p=%+v err=%v", p, err)
	}

	// 二次初始化必须被防重拦截。
	if _, err := svc.SetupLocalAdmin(ctx, "attacker", "Attacker", "StrongPass!2026"); !errors.Is(err, ErrAlreadyInitialized) {
		t.Fatalf("重复初始化应返回 ErrAlreadyInitialized，实际 %v", err)
	}

	// 错误密码登录被拒。
	if _, err := svc.LoginWithPassword(ctx, "firefly", "wrong-pass", "127.0.0.1", "test"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("错误密码应返回 ErrInvalidCredentials，实际 %v", err)
	}

	// 正确密码签发会话，验证有效后执行登出吊销。
	sess, err := svc.LoginWithPassword(ctx, "firefly", "StrongPass!2026", "127.0.0.1", "test")
	if err != nil || sess.AccessToken == "" || sess.CSRFToken == "" {
		t.Fatalf("登录失败: sess=%+v err=%v", sess, err)
	}
	got, err := svc.VerifyAccessSession(ctx, sess.AccessToken)
	if err != nil || got.Username != "firefly" || !got.IsPlatformOwner {
		t.Fatalf("校验会话失败: got=%+v err=%v", got, err)
	}

	if err := svc.RevokeAccessSession(ctx, sess.AccessToken); err != nil {
		t.Fatalf("吊销会话失败: %v", err)
	}
	if _, err := svc.VerifyAccessSession(ctx, sess.AccessToken); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("吊销后会话应失效，实际 %v", err)
	}
}
