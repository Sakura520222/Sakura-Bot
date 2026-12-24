// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package tenant

import "time"

// 确定性默认租户与默认社区 UUIDv7（32 位小写十六进制），
// 用于 2.6.x 存量自部署平滑升级与单租户默认归属（RFC §4.3.2）。
const (
	DefaultTenantID    = "00000000000070008000000000000001"
	DefaultTenantSlug  = "default"
	DefaultCommunityID = "00000000000070008000000000000002"
)

// 平台与租户标准角色常量（RFC §2.3）。
const (
	RolePlatformOwner   = "platform_owner"
	RolePlatformOps     = "platform_ops"
	RoleTenantOwner     = "tenant_owner"
	RoleCommunityMember = "community_member"
	RoleTenantAdmin     = "tenant_admin"
	RoleCommunityAdmin  = "community_admin"
	RoleModerator       = "moderator"
	RoleOperator        = "operator"
	RoleAnalyst         = "analyst"
	RoleAuditor         = "auditor"
)

// TenantStatus 租户生命周期状态。
type TenantStatus string

const (
	TenantStatusActive    TenantStatus = "active"
	TenantStatusSuspended TenantStatus = "suspended"
	TenantStatusDeleting  TenantStatus = "deleting"
	TenantStatusDeleted   TenantStatus = "deleted"
)

// ChatType 标识受管 Telegram Chat 类型。
type ChatType string

const (
	ChatTypeChannel    ChatType = "channel"
	ChatTypeSupergroup ChatType = "supergroup"
	ChatTypeGroup      ChatType = "group"
)

// AdminSyncPolicy 定义 Telegram 端内群管权限同步模式（RFC §2.3.1）。
type AdminSyncPolicy string

const (
	AdminSyncModerator     AdminSyncPolicy = "sync_moderator"
	AdminSyncStrictWebOnly AdminSyncPolicy = "strict_webui_only"
)

// Tenant 表示平台逻辑隔离、计费与配额的硬边界。
type Tenant struct {
	ID            string       `json:"id"`
	Slug          string       `json:"slug"`
	Name          string       `json:"name"`
	Status        TenantStatus `json:"status"`
	DefaultLocale string       `json:"default_locale"`
	Timezone      string       `json:"timezone"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
}

// Community 表示一个社区业务聚合根（聚合频道、讨论群与对应策略）。
type Community struct {
	ID              string          `json:"id"`
	TenantID        string          `json:"tenant_id"`
	Slug            string          `json:"slug"`
	Name            string          `json:"name"`
	Locale          string          `json:"locale"`
	AdminSyncPolicy AdminSyncPolicy `json:"telegram_admin_sync_policy"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

// ManagedChat 表示归属单一社区与租户的受管 Telegram 频道/群组资产（RFC §2.4）。
// TelegramChatID 采用 Bot API/TDLib 规范带符号 BIGINT（-100... / -...），全平台唯一。
type ManagedChat struct {
	ID             string    `json:"id"`
	TenantID       string    `json:"tenant_id"`
	CommunityID    string    `json:"community_id"`
	TelegramChatID int64     `json:"telegram_chat_id"`
	ChatType       ChatType  `json:"chat_type"`
	Title          string    `json:"title"`
	Username       string    `json:"username,omitempty"`
	LinkedChatID   *int64    `json:"linked_chat_id,omitempty"`
	Enabled        bool      `json:"enabled"`
	VerifiedAt     time.Time `json:"verified_at"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// ExternalSourceChat 表示不占用资产唯一归属权的外部数据源频道引用（如转发上游）。
type ExternalSourceChat struct {
	ID             string    `json:"id"`
	TenantID       string    `json:"tenant_id"`
	CommunityID    string    `json:"community_id"`
	TelegramChatID *int64    `json:"telegram_chat_id,omitempty"`
	Username       string    `json:"username,omitempty"`
	SourceRef      string    `json:"source_ref"`
	Title          string    `json:"title"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}
