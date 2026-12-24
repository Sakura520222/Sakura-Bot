// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package rbac 实现 Sakura-Bot 3.0 的平台/租户/社区三级 RBAC + ABAC 权限模型
// 与 Telegram 端内权限映射规范（RFC §2.3 & §2.3.1）。
package rbac

import (
	"errors"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Permission 表示标准细粒度操作权限。
type Permission string

const (
	// 平台级权限
	PermPlatformAdmin Permission = "platform.admin"
	PermPlatformOps   Permission = "platform.ops"

	// 租户与高危资产权限（永不向未绑定 platform_user 的纯 Telegram 群管开放）
	PermTenantManage  Permission = "tenant.manage"
	PermBillingManage Permission = "billing.manage"
	PermTeamManage    Permission = "team.manage"
	PermBYOKManage    Permission = "ai.byok.manage"
	PermChatBind      Permission = "chat.bind"
	PermRuleDelete    Permission = "rule.delete"
	PermApprovalL3    Permission = "agent.approval.l3"

	// 社区日常治理与运营权限
	PermCommunityManage Permission = "community.manage"
	PermGuardModerate   Permission = "guard.moderate"
	PermContentOperate  Permission = "content.operate"
	PermAnalyticsRead   Permission = "analytics.read"
	PermAuditRead       Permission = "audit.read"
)

var (
	// ErrForbidden 表示当前主体缺少执行目标操作所需的 RBAC/ABAC 权限。
	ErrForbidden = errors.New("权限不足，拒绝执行该操作")
	// ErrCrossTenantDenied 表示试图越权访问其他租户的资源。
	ErrCrossTenantDenied = errors.New("禁止跨租户访问资源")
	// ErrPlatformUserRequired 表示高危操作必须由已认证的平台账号执行。
	ErrPlatformUserRequired = errors.New("该高危操作要求绑定并登录平台账号且具备明确 RBAC 角色")
)

// Subject 表示正在请求鉴权的主体。
type Subject struct {
	UserID          string
	TenantID        string
	Roles           []string
	IsPlatformOwner bool
	Authenticated   bool
}

// Resource 表示待访问的受保护资源属性（ABAC 上下文）。
type Resource struct {
	TenantID    string
	CommunityID string
	Kind        string
}

// highRiskPermissions 列出 RFC §2.3.1 明确禁止仅凭 Telegram 群管身份执行的高危操作。
var highRiskPermissions = map[Permission]bool{
	PermPlatformAdmin: true,
	PermPlatformOps:   true,
	PermTenantManage:  true,
	PermBillingManage: true,
	PermTeamManage:    true,
	PermBYOKManage:    true,
	PermChatBind:      true,
	PermRuleDelete:    true,
	PermApprovalL3:    true,
}

// IsHighRisk 返回指定权限是否属于必须经过认证 platform_user RBAC 校验的高危操作。
func IsHighRisk(perm Permission) bool {
	return highRiskPermissions[perm]
}

// rolePermissions 定义 RFC §2.3 标准 9 角色的静态权限矩阵。
var rolePermissions = map[string]map[Permission]bool{
	tenant.RolePlatformOwner: {
		PermPlatformAdmin: true,
		PermPlatformOps:   true,
		PermAuditRead:     true,
		PermAnalyticsRead: true,
	},
	tenant.RolePlatformOps: {
		PermPlatformOps:   true,
		PermAuditRead:     true,
		PermAnalyticsRead: true,
	},
	tenant.RoleTenantOwner: {
		PermTenantManage:    true,
		PermBillingManage:   true,
		PermTeamManage:      true,
		PermBYOKManage:      true,
		PermChatBind:        true,
		PermRuleDelete:      true,
		PermApprovalL3:      true,
		PermCommunityManage: true,
		PermGuardModerate:   true,
		PermContentOperate:  true,
		PermAnalyticsRead:   true,
		PermAuditRead:       true,
	},
	tenant.RoleTenantAdmin: {
		PermBYOKManage:      true,
		PermChatBind:        true,
		PermRuleDelete:      true,
		PermApprovalL3:      true,
		PermCommunityManage: true,
		PermGuardModerate:   true,
		PermContentOperate:  true,
		PermAnalyticsRead:   true,
		PermAuditRead:       true,
	},
	tenant.RoleCommunityAdmin: {
		PermChatBind:        true,
		PermRuleDelete:      true,
		PermCommunityManage: true,
		PermGuardModerate:   true,
		PermContentOperate:  true,
		PermAnalyticsRead:   true,
	},
	tenant.RoleModerator: {
		PermGuardModerate: true,
		PermAnalyticsRead: true,
	},
	tenant.RoleOperator: {
		PermContentOperate: true,
		PermAnalyticsRead:  true,
	},
	tenant.RoleAnalyst: {
		PermAnalyticsRead: true,
	},
	tenant.RoleAuditor: {
		PermAuditRead:     true,
		PermAnalyticsRead: true,
	},
}

// Authorize 执行 RBAC + ABAC 权限判定：
//  1. 平台级权限仅放行 platform_owner / platform_ops（且 platform_owner 默认不隐式越权读取他租户私有数据，符合 RFC §2.2）；
//  2. 租户级与社区级资源强制校验 subject.TenantID == resource.TenantID，防止跨租户 IDOR；
//  3. 检查主体持有的角色集合是否授予目标权限。
func Authorize(sub Subject, perm Permission, res Resource) error {
	if !sub.Authenticated || strings.TrimSpace(sub.UserID) == "" {
		return ErrForbidden
	}

	// 平台级权限校验（与租户归属解耦）。
	if perm == PermPlatformAdmin {
		if sub.IsPlatformOwner || hasRole(sub.Roles, tenant.RolePlatformOwner) {
			return nil
		}
		return ErrForbidden
	}
	if perm == PermPlatformOps {
		if sub.IsPlatformOwner || hasRole(sub.Roles, tenant.RolePlatformOwner) || hasRole(sub.Roles, tenant.RolePlatformOps) {
			return nil
		}
		return ErrForbidden
	}

	// 租户作用域资源必须严格匹配 TenantID（RFC §2.2：平台所有者默认不含租户私有数据直读权）。
	targetTenant := strings.TrimSpace(res.TenantID)
	if targetTenant != "" {
		if strings.TrimSpace(sub.TenantID) == "" || sub.TenantID != targetTenant {
			return ErrCrossTenantDenied
		}
	}

	for _, r := range sub.Roles {
		if targetTenant != "" && (r == tenant.RolePlatformOwner || r == tenant.RolePlatformOps) {
			continue
		}
		perms, ok := rolePermissions[strings.TrimSpace(r)]
		if ok && perms[perm] {
			return nil
		}
	}
	return ErrForbidden
}

func hasRole(roles []string, target string) bool {
	for _, r := range roles {
		if strings.TrimSpace(r) == target {
			return true
		}
	}
	return false
}
