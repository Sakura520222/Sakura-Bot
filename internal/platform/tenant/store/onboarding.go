// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	// BindChallengeTTL 定义 Bot-First 一次性绑定令牌有效期（15 分钟）。
	BindChallengeTTL = 15 * time.Minute
)

var (
	// ErrInvalidBindChallenge 表示一次性绑定令牌不存在、已过期或已使用。
	ErrInvalidBindChallenge = errors.New("绑定令牌无效、已过期或已被使用")
	// ErrNotChatAdmin 表示实时校验未确认操作者为目标群组/频道的授权管理员或创建者。
	ErrNotChatAdmin = errors.New("实时校验失败：发起者不是目标群组/频道的创建者或具备管理权限的管理员")
	// ErrBotNotReady 表示目标群组/频道尚未正确添加平台 Bot 或缺少基础权限。
	ErrBotNotReady = errors.New("平台 Bot 尚未加入目标群组/频道或缺少管理员权限")
)

// BindChallenge 表示 Bot-First 社区接入的一次性防抢注绑定令牌（RFC §2.4）。
type BindChallenge struct {
	Token                string    `json:"token"`
	TenantID             string    `json:"tenant_id"`
	CommunityID          string    `json:"community_id"`
	ActorUserID          string    `json:"actor_user_id"`
	ExpectedTelegramUser int64     `json:"expected_telegram_user_id,omitempty"`
	ExpiresAt            time.Time `json:"expires_at"`
	GroupDeepLink        string    `json:"group_deep_link,omitempty"`
	ChannelDeepLink      string    `json:"channel_deep_link,omitempty"`
}

// ChatBindVerifier 抽象绑定受管 Chat 时对 Telegram API 的实时核验能力。
type ChatBindVerifier interface {
	VerifyUserAndBot(ctx context.Context, canonicalChatID int64, telegramUserID int64) (userStatus rbac.TelegramMemberStatus, botIsAdmin bool, err error)
}

// OnboardingService 负责 Bot-First 一键防抢注社区接入闭环。
type OnboardingService struct {
	repo     *Repository
	sessions *sessions.Store
}

// NewOnboardingService 构造 Bot-First 社区接入服务。
func NewOnboardingService(repo *Repository, sessionStore *sessions.Store) *OnboardingService {
	return &OnboardingService{
		repo:     repo,
		sessions: sessionStore,
	}
}

// CreateBindChallenge 为当前租户下指定社区签发一次性防抢注绑定令牌与 Deep Link。
func (o *OnboardingService) CreateBindChallenge(
	ctx context.Context,
	communityID string,
	actorUserID string,
	expectedTelegramUserID int64,
	botUsername string,
) (*BindChallenge, error) {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	communityID = strings.TrimSpace(communityID)
	if communityID == "" {
		return nil, ErrNotFound
	}
	// 校验社区归属当前租户，防跨租户伪造 Challenge。
	row, err := o.repo.scoped.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM communities WHERE id = ? AND tenant_id = ?`,
		communityID, tenantID,
	)
	if err != nil {
		return nil, err
	}
	var owned int
	if err := row.Scan(&owned); err != nil {
		return nil, err
	}
	if owned == 0 {
		return nil, ErrNotFound
	}

	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	tok := hex.EncodeToString(raw)

	ch := BindChallenge{
		Token:                tok,
		TenantID:             tenantID,
		CommunityID:          communityID,
		ActorUserID:          strings.TrimSpace(actorUserID),
		ExpectedTelegramUser: expectedTelegramUserID,
		ExpiresAt:            time.Now().UTC().Add(BindChallengeTTL),
	}
	uname := strings.TrimPrefix(strings.TrimSpace(botUsername), "@")
	if uname != "" {
		ch.GroupDeepLink = fmt.Sprintf("https://t.me/%s?startgroup=bind_%s", uname, tok)
		ch.ChannelDeepLink = fmt.Sprintf("https://t.me/%s?startchannel=bind_%s", uname, tok)
	}

	if _, err := o.sessions.Put(ctx, sessions.KindChatBindChallenge, 0, tok, ch, BindChallengeTTL); err != nil {
		return nil, err
	}
	return &ch, nil
}

// VerifyAndBindChat 原子消费一次性绑定令牌、实时校验 Telegram 管理员与 Bot 权限并完成防抢注绑定。
func (o *OnboardingService) VerifyAndBindChat(
	ctx context.Context,
	challengeToken string,
	rawChatID int64,
	chatType tenant.ChatType,
	title string,
	username string,
	telegramUserID int64,
	verifier ChatBindVerifier,
) (*tenant.ManagedChat, error) {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	tok := strings.TrimPrefix(strings.TrimSpace(challengeToken), "bind_")
	if tok == "" {
		return nil, ErrInvalidBindChallenge
	}
	if telegramUserID <= 0 {
		return nil, rbac.ErrAnonymousAdminBlocked
	}
	canonicalChatID, err := tenant.ToCanonicalChannelID(rawChatID)
	if err != nil {
		return nil, err
	}

	// 1. 原子消费一次性绑定 Challenge（防重放与跨租户盗用）。
	rec, err := o.sessions.Consume(ctx, sessions.KindChatBindChallenge, 0, tok)
	if err != nil {
		if errors.Is(err, sessions.ErrNotFound) {
			return nil, ErrInvalidBindChallenge
		}
		return nil, err
	}
	var ch BindChallenge
	if err := json.Unmarshal(rec.Payload, &ch); err != nil || ch.TenantID != tenantID {
		return nil, ErrInvalidBindChallenge
	}
	if ch.ExpectedTelegramUser > 0 && ch.ExpectedTelegramUser != telegramUserID {
		return nil, ErrNotChatAdmin
	}

	// 2. 实时核验操作者是否为该 Chat 的 creator 或授权 administrator 且 Bot 已入群/频道。
	if verifier == nil {
		return nil, ErrNotChatAdmin
	}
	status, botReady, err := verifier.VerifyUserAndBot(ctx, canonicalChatID, telegramUserID)
	if err != nil {
		return nil, fmt.Errorf("实时校验 Telegram 群管身份失败: %w", err)
	}
	if !status.CanBindChat() {
		return nil, ErrNotChatAdmin
	}
	if !botReady {
		return nil, ErrBotNotReady
	}

	// 3. 写入全局唯一归属 managed_chats（已有归属直接触发 ErrChatAlreadyBound 防抢注）。
	return o.repo.BindManagedChat(ctx, ch.CommunityID, canonicalChatID, chatType, title, username)
}
