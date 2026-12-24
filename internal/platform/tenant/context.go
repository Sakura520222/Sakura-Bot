// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package tenant 定义 Sakura-Bot 3.0 的逻辑多租户核心上下文、领域模型、
// 规范化 Telegram Chat ID 解析器与 P0 数据库迁移定义。
package tenant

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
)

var (
	// ErrMissingTenantContext 表示请求上下文中缺失有效的租户隔离信息（Fail-Closed）。
	ErrMissingTenantContext = errors.New("缺少有效的租户上下文 (TenantContext)")
	// ErrCrossTenantAccess 表示检测到跨租户访问或上下文租户冲突。
	ErrCrossTenantAccess = errors.New("检测到跨租户越权访问")
)

// Context 承载已由认证/路由层校验过的请求级租户隔离上下文（RFC §3.1 / §4.2）。
type Context struct {
	CommunityRoles map[string]string
	TenantID       string
	CommunityID    string
	ActorID        string
	Roles          []string
	Locale         string
	TraceID        string
}

type tenantContextKey struct{}

// ContextProvided distinguishes an invalid explicit scope from legacy callers
// which predate tenant routing entirely.
func ContextProvided(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, ok := ctx.Value(tenantContextKey{}).(Context)
	return ok
}

// WithContext 将经过校验的 TenantContext 注入 ctx。
func WithContext(ctx context.Context, tc Context) context.Context {
	tc.TenantID = strings.TrimSpace(tc.TenantID)
	tc.CommunityID = strings.TrimSpace(tc.CommunityID)
	tc.ActorID = strings.TrimSpace(tc.ActorID)
	tc.Locale = strings.TrimSpace(tc.Locale)
	tc.TraceID = strings.TrimSpace(tc.TraceID)
	tc.CommunityRoles = maps.Clone(tc.CommunityRoles)
	if len(tc.Roles) > 0 {
		tc.Roles = slices.Clone(tc.Roles)
	}
	return context.WithValue(ctx, tenantContextKey{}, tc)
}

// FromContext 从 ctx 读取 TenantContext；缺失或 TenantID 为空时返回 ok=false。
func FromContext(ctx context.Context) (Context, bool) {
	if ctx == nil {
		return Context{}, false
	}
	tc, ok := ctx.Value(tenantContextKey{}).(Context)
	if !ok || strings.TrimSpace(tc.TenantID) == "" {
		return Context{}, false
	}
	return tc, true
}

// RequireContext 从 ctx 提取 TenantContext，缺失时 Fail-Closed 返回 ErrMissingTenantContext。
func RequireContext(ctx context.Context) (Context, error) {
	tc, ok := FromContext(ctx)
	if !ok {
		return Context{}, ErrMissingTenantContext
	}
	return tc, nil
}

// RequireTenantID 仅提取并校验 TenantID，缺失时返回 ErrMissingTenantContext。
func RequireTenantID(ctx context.Context) (string, error) {
	tc, err := RequireContext(ctx)
	if err != nil {
		return "", err
	}
	return tc.TenantID, nil
}

// HasRole 判断上下文中的操作者是否持有任一指定角色。
func (c Context) HasRole(roles ...string) bool {
	for _, want := range roles {
		if slices.Contains(c.Roles, want) {
			return true
		}
	}
	return false
}

// LegacyAdminActorID is the deployment administrator authenticated by the original WebUI.
const LegacyAdminActorID = "admin"

// DefaultSelfHostedContext 返回单机自部署兼容模式下的默认租户上下文。
func DefaultSelfHostedContext(actorID, locale string) Context {
	return Context{
		TenantID:    DefaultTenantID,
		CommunityID: DefaultCommunityID,
		ActorID:     actorID,
		Roles:       []string{RolePlatformOwner, RoleTenantOwner},
		Locale:      locale,
	}
}
