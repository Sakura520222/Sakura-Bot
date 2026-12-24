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
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	// ErrAnonymousAdminBlocked 拦截匿名管理员与频道马甲越权触发管理动作（RFC §2.3.1）。
	ErrAnonymousAdminBlocked = errors.New("匿名管理员或频道马甲不可直接作为个人管理员身份执行该操作")
	// ErrNotTelegramAdmin 表示操作者在目标 Telegram 群/频道中不再具备管理员权限。
	ErrNotTelegramAdmin = errors.New("操作者在目标 Telegram 群组/频道中不具备所需管理员权限")
)

// TelegramActor 描述一条 Telegram 入站事件中的触发者信息。
type TelegramActor struct {
	UserID           int64
	SenderChatID     int64
	IsAnonymousAdmin bool
	LinkedSubject    *Subject // 若已绑定 platform_users 则填充，否则为 nil
}

// TelegramMemberStatus 描述通过 Telegram API 实时获取的群/频道成员权限快照。
type TelegramMemberStatus struct {
	Status             string // creator | administrator | member | restricted | left | kicked
	CanRestrictMembers bool
	CanDeleteMessages  bool
	CanManageChat      bool
	CanPromoteMembers  bool
}

// IsAdmin 返回该成员是否具备有效群管身份。
func (s TelegramMemberStatus) IsAdmin() bool {
	return s.Status == "creator" || s.Status == "administrator"
}

// CanModerate 返回该成员是否具备执行 Guard 审核/处罚的对等 Telegram 权限。
func (s TelegramMemberStatus) CanModerate() bool {
	if s.Status == "creator" {
		return true
	}
	return s.Status == "administrator" && (s.CanRestrictMembers || s.CanDeleteMessages || s.CanManageChat)
}

// CanBindChat 返回该成员是否具备将频道/群组接入平台的授权资格（RFC §2.4）。
func (s TelegramMemberStatus) CanBindChat() bool {
	if s.Status == "creator" {
		return true
	}
	return s.Status == "administrator" && (s.CanManageChat || s.CanPromoteMembers)
}

// TelegramMemberChecker 抽象实时查询 Telegram getChatMember 的外部接口。
type TelegramMemberChecker interface {
	GetChatMember(ctx context.Context, chatID, userID int64) (TelegramMemberStatus, error)
}

type memberCacheKey struct {
	chatID int64
	userID int64
}

type cachedMember struct {
	status    TelegramMemberStatus
	expiresAt time.Time
}

// TelegramPermissionResolver 实现 RFC §2.3.1 Telegram 端内权限真相源与映射规则：
//   - sync_moderator（默认）：实时校验 Telegram 群管身份（短 TTL 缓存 + chat_member 事件即时失效），
//     允许未注册 WebUI 的群管执行对等 moderator 操作；
//   - strict_webui_only：双校验，必须同时满足已注册社区 RBAC 角色与实时 Telegram 管理员身份；
//   - 高危资产操作（billing / chat.bind / byok / rule.delete / L3 / team）：永远要求认证 platform_user RBAC；
//   - 匿名管理员与频道马甲（UserID <= 0 / IsAnonymousAdmin / SenderChatID != 0）：严禁映射为个人管理身份。
type TelegramPermissionResolver struct {
	checker TelegramMemberChecker
	ttl     time.Duration
	nowFn   func() time.Time

	mu    sync.RWMutex
	cache map[memberCacheKey]cachedMember
}

// NewTelegramPermissionResolver 构造端内权限解析器（默认缓存 TTL 60 秒）。
func NewTelegramPermissionResolver(checker TelegramMemberChecker, cacheTTL time.Duration) *TelegramPermissionResolver {
	if cacheTTL <= 0 {
		cacheTTL = 60 * time.Second
	}
	return &TelegramPermissionResolver{
		checker: checker,
		ttl:     cacheTTL,
		nowFn:   func() time.Time { return time.Now().UTC() },
		cache:   make(map[memberCacheKey]cachedMember),
	}
}

// InvalidateChatMember 在监听到 Telegram chat_member 权限变更时立即失效缓存，确保撤权秒级生效。
func (r *TelegramPermissionResolver) InvalidateChatMember(chatID, userID int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	delete(r.cache, memberCacheKey{chatID: chatID, userID: userID})
	r.mu.Unlock()
}

// AuthorizeInChat 判定 Telegram 端内操作者是否可在目标社区/Chat 中执行指定权限。
func (r *TelegramPermissionResolver) AuthorizeInChat(
	ctx context.Context,
	policy tenant.AdminSyncPolicy,
	res Resource,
	chatID int64,
	actor TelegramActor,
	perm Permission,
) error {
	// 1. 匿名管理员与频道马甲一律阻断（RFC §2.3.1 条款 3）。
	if actor.IsAnonymousAdmin || actor.SenderChatID != 0 || actor.UserID <= 0 {
		return ErrAnonymousAdminBlocked
	}

	// 2. 高危资产操作永远要求已认证的 platform_user 且具备明确 RBAC 角色（RFC §2.3.1 条款 2）。
	if IsHighRisk(perm) {
		if actor.LinkedSubject == nil || !actor.LinkedSubject.Authenticated {
			return ErrPlatformUserRequired
		}
		if err := Authorize(*actor.LinkedSubject, perm, res); err != nil {
			return err
		}
	}

	// 3. 实时校验（带短 TTL 缓存）Telegram 端内管理员真相源：一旦在群内被撤销管理员，操作立即失效。
	memberStatus, err := r.getMemberStatus(ctx, chatID, actor.UserID)
	if err != nil {
		return err
	}
	if !memberStatus.IsAdmin() {
		return ErrNotTelegramAdmin
	}
	if perm == PermGuardModerate && !memberStatus.CanModerate() {
		return ErrNotTelegramAdmin
	}
	if perm == PermChatBind && !memberStatus.CanBindChat() {
		return ErrNotTelegramAdmin
	}

	// 4. 按社区策略分支判定 WebUI RBAC 要求。
	if policy == "" {
		policy = tenant.AdminSyncModerator
	}
	switch policy {
	case tenant.AdminSyncStrictWebOnly:
		// 严格模式：必须同时具备已绑定且通过 RBAC 校验的 platform_user。
		if actor.LinkedSubject == nil || !actor.LinkedSubject.Authenticated {
			return ErrPlatformUserRequired
		}
		return Authorize(*actor.LinkedSubject, perm, res)

	case tenant.AdminSyncModerator:
		// 低摩擦默认模式：
		// - 若已绑定 platform_user 且校验通过直接放行；
		// - 若未绑定 platform_user，仅放行与 Telegram 群管对等的 moderator 操作（Guard 审核/封禁/解封）。
		if actor.LinkedSubject != nil && actor.LinkedSubject.Authenticated {
			if err := Authorize(*actor.LinkedSubject, perm, res); err == nil {
				return nil
			}
		}
		if perm == PermGuardModerate && memberStatus.CanModerate() {
			return nil
		}
		return ErrPlatformUserRequired

	default:
		return ErrForbidden
	}
}

func (r *TelegramPermissionResolver) getMemberStatus(ctx context.Context, chatID, userID int64) (TelegramMemberStatus, error) {
	if r == nil || r.checker == nil {
		return TelegramMemberStatus{}, ErrNotTelegramAdmin
	}
	key := memberCacheKey{chatID: chatID, userID: userID}
	now := r.nowFn()

	r.mu.RLock()
	entry, ok := r.cache[key]
	r.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		return entry.status, nil
	}

	status, err := r.checker.GetChatMember(ctx, chatID, userID)
	if err != nil {
		return TelegramMemberStatus{}, err
	}
	r.mu.Lock()
	r.cache[key] = cachedMember{status: status, expiresAt: now.Add(r.ttl)}
	r.mu.Unlock()
	return status, nil
}
