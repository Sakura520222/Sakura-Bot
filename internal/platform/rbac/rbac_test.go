// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package rbac

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type stubMemberChecker struct {
	statuses map[int64]TelegramMemberStatus
	calls    int
}

func (s *stubMemberChecker) GetChatMember(_ context.Context, _ int64, userID int64) (TelegramMemberStatus, error) {
	s.calls++
	return s.statuses[userID], nil
}

func TestAuthorizeRBACAndCrossTenantIsolation(t *testing.T) {
	tenantA := "0000000000007000800000000000000a"
	tenantB := "0000000000007000800000000000000b"

	ownerA := Subject{
		UserID:        "u1",
		TenantID:      tenantA,
		Roles:         []string{tenant.RoleTenantOwner},
		Authenticated: true,
	}
	if err := Authorize(ownerA, PermBillingManage, Resource{TenantID: tenantA}); err != nil {
		t.Fatalf("同租户 owner 应允许管理计费: %v", err)
	}
	if err := Authorize(ownerA, PermBillingManage, Resource{TenantID: tenantB}); !errors.Is(err, ErrCrossTenantDenied) {
		t.Fatalf("跨租户访问必须被拒绝，got=%v", err)
	}
	if err := Authorize(ownerA, PermPlatformAdmin, Resource{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("普通租户 owner 不得访问平台管理，got=%v", err)
	}

	// RFC §2.2：平台所有者默认不含跨租户私有数据直读权。
	platformOnly := Subject{
		UserID:          "p1",
		TenantID:        tenantA,
		Roles:           []string{tenant.RolePlatformOwner},
		IsPlatformOwner: true,
		Authenticated:   true,
	}
	if err := Authorize(platformOnly, PermPlatformAdmin, Resource{}); err != nil {
		t.Fatalf("platform_owner 应允许平台级管理: %v", err)
	}
	if err := Authorize(platformOnly, PermGuardModerate, Resource{TenantID: tenantB}); !errors.Is(err, ErrCrossTenantDenied) {
		t.Fatalf("platform_owner 默认不得越权操作他租户资源，got=%v", err)
	}

	modA := Subject{
		UserID:        "m1",
		TenantID:      tenantA,
		Roles:         []string{tenant.RoleModerator},
		Authenticated: true,
	}
	if err := Authorize(modA, PermGuardModerate, Resource{TenantID: tenantA}); err != nil {
		t.Fatalf("moderator 应允许 Guard 审核: %v", err)
	}
	if err := Authorize(modA, PermRuleDelete, Resource{TenantID: tenantA}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("moderator 不得删除规则，got=%v", err)
	}
}

func TestTelegramPermissionResolverPolicies(t *testing.T) {
	ctx := context.Background()
	tenantA := "0000000000007000800000000000000a"
	chatID := int64(-1001234567890)
	res := Resource{TenantID: tenantA, CommunityID: "c1"}

	checker := &stubMemberChecker{
		statuses: map[int64]TelegramMemberStatus{
			1001: {Status: "administrator", CanRestrictMembers: true, CanDeleteMessages: true},
			1002: {Status: "creator"},
			1003: {Status: "member"},
		},
	}
	resolver := NewTelegramPermissionResolver(checker, 30*time.Second)

	// 1. sync_moderator 默认模式：未绑定 WebUI 的群管允许执行对等 Guard 审核。
	if err := resolver.AuthorizeInChat(ctx, tenant.AdminSyncModerator, res, chatID, TelegramActor{UserID: 1001}, PermGuardModerate); err != nil {
		t.Fatalf("sync_moderator 应允许 Telegram 群管执行 Guard 审核: %v", err)
	}

	// 2. 但高危操作（删除规则 / 计费 / L3 审批）即便是群主未绑定 platform_user 也必须拦截！
	if err := resolver.AuthorizeInChat(ctx, tenant.AdminSyncModerator, res, chatID, TelegramActor{UserID: 1002}, PermRuleDelete); !errors.Is(err, ErrPlatformUserRequired) {
		t.Fatalf("未绑定 platform_user 的群主不得执行高危删规则，got=%v", err)
	}
	if err := resolver.AuthorizeInChat(ctx, tenant.AdminSyncModerator, res, chatID, TelegramActor{UserID: 1002}, PermApprovalL3); !errors.Is(err, ErrPlatformUserRequired) {
		t.Fatalf("未绑定 platform_user 的群主不得审批 L3，got=%v", err)
	}

	// 3. 匿名管理员与频道马甲一律阻断（RFC §2.3.1 条款 3）。
	if err := resolver.AuthorizeInChat(ctx, tenant.AdminSyncModerator, res, chatID, TelegramActor{UserID: 1002, IsAnonymousAdmin: true}, PermGuardModerate); !errors.Is(err, ErrAnonymousAdminBlocked) {
		t.Fatalf("匿名管理员必须被阻断，got=%v", err)
	}
	if err := resolver.AuthorizeInChat(ctx, tenant.AdminSyncModerator, res, chatID, TelegramActor{UserID: 1002, SenderChatID: -100999}, PermGuardModerate); !errors.Is(err, ErrAnonymousAdminBlocked) {
		t.Fatalf("频道马甲必须被阻断，got=%v", err)
	}

	// 4. strict_webui_only 模式：未绑定 WebUI 的群管连 Guard 审核也不放行；绑定后放行。
	if err := resolver.AuthorizeInChat(ctx, tenant.AdminSyncStrictWebOnly, res, chatID, TelegramActor{UserID: 1001}, PermGuardModerate); !errors.Is(err, ErrPlatformUserRequired) {
		t.Fatalf("strict_webui_only 下未绑定群管应被拒绝，got=%v", err)
	}
	linkedMod := &Subject{
		UserID:        "u-mod",
		TenantID:      tenantA,
		Roles:         []string{tenant.RoleModerator},
		Authenticated: true,
	}
	if err := resolver.AuthorizeInChat(ctx, tenant.AdminSyncStrictWebOnly, res, chatID, TelegramActor{UserID: 1001, LinkedSubject: linkedMod}, PermGuardModerate); err != nil {
		t.Fatalf("strict_webui_only 下已绑定且为群管应放行: %v", err)
	}

	// 5. 群管被撤权 + InvalidateChatMember 后必须立即失效！
	checker.statuses[1001] = TelegramMemberStatus{Status: "member"}
	resolver.InvalidateChatMember(chatID, 1001)
	if err := resolver.AuthorizeInChat(ctx, tenant.AdminSyncStrictWebOnly, res, chatID, TelegramActor{UserID: 1001, LinkedSubject: linkedMod}, PermGuardModerate); !errors.Is(err, ErrNotTelegramAdmin) {
		t.Fatalf("撤销群管后权限应即时失效，got=%v", err)
	}
}
