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
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// TelegramOIDCProfile 描述来自 Telegram OIDC（含既有 Wiki 登录流）校验通过的不可变身份声明。
type TelegramOIDCProfile struct {
	TelegramID      int64
	Username        string
	DisplayName     string
	IsPlatformOwner bool
	Locale          string
}

// UpsertTelegramOIDCUser 将 Telegram OIDC 登录身份幂等融合进 platform_users + user_identities（RFC §2.5）。
//   - 若已存在 (provider='telegram_oidc', subject='<tg_id>') 记录，则刷新展示名/元信息并返回现有 Principal；
//   - 若尚不存在，则创建对应 platform_users 与 user_identities，并在 isPlatformOwner=true 时绑定默认租户。
func (s *Service) UpsertTelegramOIDCUser(ctx context.Context, profile TelegramOIDCProfile) (*Principal, error) {
	if s == nil || s.platform == nil || s.platform.Raw() == nil {
		return nil, errors.New("身份数据库未初始化")
	}
	if profile.TelegramID <= 0 {
		return nil, errors.New("无效的 Telegram 用户 ID")
	}
	subject := strconv.FormatInt(profile.TelegramID, 10)
	displayName := strings.TrimSpace(profile.DisplayName)
	if displayName == "" {
		displayName = strings.TrimPrefix(strings.TrimSpace(profile.Username), "@")
	}
	if displayName == "" {
		displayName = "tg_" + subject
	}
	locale := strings.TrimSpace(profile.Locale)
	if locale == "" {
		locale = "zh-CN"
	}

	metaBytes, _ := json.Marshal(map[string]any{
		"telegram_id": profile.TelegramID,
		"tg_username": strings.TrimPrefix(strings.TrimSpace(profile.Username), "@"),
	})
	nowStr := time.Now().UTC().Format("2006-01-02 15:04:05.000000")

	var userID, username, status, existingLocale string
	var isOwner bool
	err := s.platform.Raw().QueryRowContext(ctx, `
		SELECT u.id, u.username, u.status, u.locale, u.is_platform_owner
		FROM user_identities ui
		JOIN platform_users u ON u.id = ui.user_id
		WHERE ui.provider = ? AND ui.subject = ?
	`, ProviderTelegramOIDC, subject).Scan(&userID, &username, &status, &existingLocale, &isOwner)
	if err == nil {
		if status != "active" {
			return nil, ErrInvalidCredentials
		}
		if profile.IsPlatformOwner && !isOwner {
			isOwner = true
			_, _ = s.platform.Raw().ExecContext(ctx,
				`UPDATE platform_users SET is_platform_owner = TRUE, display_name = ?, updated_at = ? WHERE id = ?`,
				displayName, nowStr, userID,
			)
		} else {
			_, _ = s.platform.Raw().ExecContext(ctx,
				`UPDATE platform_users SET display_name = ?, updated_at = ? WHERE id = ?`,
				displayName, nowStr, userID,
			)
		}
		_, _ = s.platform.Raw().ExecContext(ctx,
			`UPDATE user_identities SET metadata = ?, updated_at = ? WHERE provider = ? AND subject = ?`,
			string(metaBytes), nowStr, ProviderTelegramOIDC, subject,
		)
		// 失败关闭：账号已不属于任何有效租户时不得回退为默认租户角色。
		tenantID, role, err := s.resolveMembership(ctx, userID, "")
		if err != nil {
			return nil, err
		}
		return &Principal{
			UserID:          userID,
			Username:        username,
			DisplayName:     displayName,
			TenantID:        tenantID,
			Roles:           buildRoles(role, isOwner),
			IsPlatformOwner: isOwner,
			Locale:          existingLocale,
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	// 新建平台账号与 Telegram OIDC 绑定。
	tx, err := s.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	userID = database.NewUUIDv7Hex()
	identityID := database.NewUUIDv7Hex()
	username = "tg_" + subject

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO platform_users (id, username, display_name, status, locale, timezone, is_platform_owner, created_at, updated_at)
		VALUES (?, ?, ?, 'active', ?, 'UTC', ?, ?, ?)
	`, userID, username, displayName, locale, profile.IsPlatformOwner, nowStr, nowStr); err != nil {
		return nil, fmt.Errorf("融合 Telegram OIDC 用户失败: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_identities (id, user_id, provider, subject, secret_hash, metadata, created_at, updated_at)
		VALUES (?, ?, ?, ?, '', ?, ?, ?)
	`, identityID, userID, ProviderTelegramOIDC, subject, string(metaBytes), nowStr, nowStr); err != nil {
		return nil, fmt.Errorf("绑定 Telegram OIDC 身份失败: %w", err)
	}

	tenantID := tenant.DefaultTenantID
	role := tenant.RoleAnalyst
	if profile.IsPlatformOwner {
		role = tenant.RoleTenantOwner
	}
	// 默认挂载为默认租户成员（若默认租户存在）。
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tenant_members (tenant_id, user_id, role, status, created_at, updated_at)
		VALUES (?, ?, ?, 'active', ?, ?)
	`, tenantID, userID, role, nowStr, nowStr); err != nil {
		return nil, fmt.Errorf("初始化 OIDC 用户租户成员关系失败: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &Principal{
		UserID:          userID,
		Username:        username,
		DisplayName:     displayName,
		TenantID:        tenantID,
		Roles:           buildRoles(role, profile.IsPlatformOwner),
		IsPlatformOwner: profile.IsPlatformOwner,
		Locale:          locale,
	}, nil
}

// IssueSessionForPrincipal 为已通过 OIDC 等外部身份验证的 Principal 签发可撤销平台会话。
func (s *Service) IssueSessionForPrincipal(ctx context.Context, principal Principal, clientIP, userAgent string) (*SessionTokens, error) {
	if s == nil || s.platform == nil || s.platform.Raw() == nil {
		return nil, errors.New("身份数据库未初始化")
	}
	return s.issueSession(ctx, principal, clientIP, userAgent)
}
