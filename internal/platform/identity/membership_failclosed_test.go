// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package identity

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// TestMembershipFailClosedAndSessionScopedRole 锁定租户成员关系解析的两个安全不变量：
//  1. 角色只取会话所绑定租户内的成员关系，绝不借用同一账号在其他租户的角色；
//  2. 成员关系失效或不存在时一律失败关闭，绝不回退为默认租户 tenant_owner。
func TestMembershipFailClosedAndSessionScopedRole(t *testing.T) {
	ctx := context.Background()
	svc := openFullIdentityTestDB(t)
	raw := svc.platform.Raw()

	if _, err := svc.CreateInviteCode(ctx, "owner-1", "BETA-CLOSED", 1, time.Hour); err != nil {
		t.Fatalf("CreateInviteCode 失败: %v", err)
	}
	sess, err := svc.RegisterWithInvite(ctx, "BETA-CLOSED", "carol", "Carol", "StrongPass!2026", "Carol Club", "zh-CN", "10.0.0.9", "test")
	if err != nil {
		t.Fatalf("RegisterWithInvite 失败: %v", err)
	}
	ownerTenant := sess.Principal.TenantID
	userID := sess.Principal.UserID

	// 同一账号另加入一个更早创建的租户，但只持有只读 analyst 角色。
	const analystTenant = "000000000000700080000000000000aa"
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO tenants (id, slug, name, status, default_locale, timezone, created_at, updated_at)
		  VALUES (?, 'analyst-space', 'Analyst Space', 'active', 'zh-CN', 'UTC', '2020-01-01 00:00:00', '2020-01-01 00:00:00')`,
			[]any{analystTenant}},
		{`INSERT INTO tenant_members (tenant_id, user_id, role, status, created_at, updated_at)
		  VALUES (?, ?, 'analyst', 'active', '2020-01-01 00:00:00', '2020-01-01 00:00:00')`,
			[]any{analystTenant, userID}},
	} {
		if _, err := raw.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			t.Fatalf("准备第二租户成员关系失败: %v", err)
		}
	}

	// 1. 会话绑定的是 ownerTenant：即使账号在更早的租户里只是 analyst，角色仍必须是该租户的 tenant_owner。
	verified, err := svc.VerifyAccessSession(ctx, sess.AccessToken)
	if err != nil {
		t.Fatalf("VerifyAccessSession 失败: %v", err)
	}
	if verified.TenantID != ownerTenant {
		t.Fatalf("会话租户被改写为其他租户: got=%s want=%s", verified.TenantID, ownerTenant)
	}
	if !slices.Equal(verified.Roles, []string{tenant.RoleTenantOwner}) {
		t.Fatalf("会话角色必须取自会话租户，实际 %v", verified.Roles)
	}

	// 2. Refresh 续期同样保持会话租户与角色，不会漂移到更早的 analyst 租户。
	renewed, err := svc.RefreshSession(ctx, sess.RefreshToken, "10.0.0.9", "test-v2")
	if err != nil {
		t.Fatalf("RefreshSession 失败: %v", err)
	}
	renewedPrincipal, err := svc.VerifyAccessSession(ctx, renewed.AccessToken)
	if err != nil || renewedPrincipal.TenantID != ownerTenant || !slices.Equal(renewedPrincipal.Roles, []string{tenant.RoleTenantOwner}) {
		t.Fatalf("续期后租户/角色漂移: principal=%+v err=%v", renewedPrincipal, err)
	}

	// 3. 登录入口选择最早加入的有效成员关系，且只拿到该租户的真实角色（analyst，而非 tenant_owner）。
	login, err := svc.LoginWithPassword(ctx, "carol", "StrongPass!2026", "10.0.0.9", "test")
	if err != nil {
		t.Fatalf("LoginWithPassword 失败: %v", err)
	}
	if login.Principal.TenantID != analystTenant || !slices.Equal(login.Principal.Roles, []string{tenant.RoleAnalyst}) {
		t.Fatalf("登录主租户应为最早加入的 analyst 租户: %+v", login.Principal)
	}

	// 4. 会话租户内的成员关系被撤销后，访问令牌与刷新令牌立即失效，且不会被降级借用其他租户继续存活。
	if _, err := raw.ExecContext(ctx,
		`UPDATE tenant_members SET status = 'revoked' WHERE tenant_id = ? AND user_id = ?`, ownerTenant, userID,
	); err != nil {
		t.Fatalf("撤销成员关系失败: %v", err)
	}
	if _, err := svc.VerifyAccessSession(ctx, renewed.AccessToken); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("成员关系撤销后访问令牌必须失效，got=%v", err)
	}
	if _, err := svc.RefreshSession(ctx, renewed.RefreshToken, "10.0.0.9", "replay"); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("成员关系撤销后刷新令牌必须失效，got=%v", err)
	}

	// 5. 账号已不属于任何有效租户：密码正确也必须拒绝登录，绝不回退为默认租户 tenant_owner。
	if _, err := raw.ExecContext(ctx,
		`UPDATE tenant_members SET status = 'revoked' WHERE tenant_id = ? AND user_id = ?`, analystTenant, userID,
	); err != nil {
		t.Fatalf("撤销剩余成员关系失败: %v", err)
	}
	if _, err := svc.LoginWithPassword(ctx, "carol", "StrongPass!2026", "10.0.0.9", "test"); !errors.Is(err, ErrNoTenantMembership) {
		t.Fatalf("无有效租户成员关系时应返回 ErrNoTenantMembership，got=%v", err)
	}
}
