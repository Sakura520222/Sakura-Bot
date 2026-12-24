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
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	// ErrInvalidInviteCode 表示邀请码不存在、已停用、已过期或已达到使用上限。
	ErrInvalidInviteCode = errors.New("邀请码无效、已过期或已用尽")
	// ErrUsernameTaken 表示用户名已被注册。
	ErrUsernameTaken = errors.New("该用户名已被占用")

	validInviteCodeRE = regexp.MustCompile(`^[A-Za-z0-9_-]{6,64}$`)
)

// InviteCode 表示 P1 内测邀请码记录。
type InviteCode struct {
	Code      string     `json:"code"`
	CreatedBy string     `json:"created_by,omitempty"`
	MaxUses   int        `json:"max_uses"`
	UsedCount int        `json:"used_count"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Disabled  bool       `json:"disabled"`
	CreatedAt time.Time  `json:"created_at"`
}

// RefreshSession 使用有效的 Refresh Token 轮换会话：立即吊销旧会话并签发全新令牌对（RFC §2.5）。
func (s *Service) RefreshSession(ctx context.Context, rawRefreshToken, clientIP, userAgent string) (*SessionTokens, error) {
	tok := strings.TrimSpace(rawRefreshToken)
	if tok == "" || s == nil || s.platform == nil || s.platform.Raw() == nil {
		return nil, ErrSessionInvalid
	}
	hash := sha256Hex(tok)
	var tenantID string
	err := s.platform.Raw().QueryRowContext(ctx,
		`SELECT tenant_id FROM auth_sessions WHERE refresh_hash=? AND revoked_at IS NULL`, hash).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionInvalid
	}
	if err != nil {
		return nil, err
	}
	tx, err := s.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.lockTenantStatus(ctx, tx, tenantID, true); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSessionInvalid
		}
		return nil, err
	}
	var sessID, role, untilRaw string
	var p Principal
	err = tx.QueryRowContext(ctx, s.locked(`SELECT s.id, s.tenant_id, CAST(s.refresh_until AS CHAR),u.id,u.username,u.display_name,u.locale,u.is_platform_owner,m.role
		FROM auth_sessions s JOIN platform_users u ON u.id=s.user_id JOIN tenant_members m ON m.tenant_id=s.tenant_id AND m.user_id=s.user_id
		WHERE s.refresh_hash=? AND s.tenant_id=? AND s.revoked_at IS NULL AND u.status='active' AND m.status='active'`), hash, tenantID).
		Scan(&sessID, &p.TenantID, &untilRaw, &p.UserID, &p.Username, &p.DisplayName, &p.Locale, &p.IsPlatformOwner, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionInvalid
	}
	if err != nil {
		return nil, err
	}
	until, ok := parseDBTime(untilRaw)
	if !ok || !until.After(time.Now()) {
		return nil, ErrSessionInvalid
	}
	res, err := tx.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, teamNow(), sessID)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, ErrSessionInvalid
	}
	p.Roles = buildRoles(role, p.IsPlatformOwner)
	tokens, err := issueSessionWith(ctx, tx, p, clientIP, userAgent)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return tokens, nil
}

// CreateInviteCode 由平台所有者签发新的内测邀请码。
func (s *Service) CreateInviteCode(ctx context.Context, createdBy, customCode string, maxUses int, ttl time.Duration) (*InviteCode, error) {
	if s == nil || s.platform == nil || s.platform.Raw() == nil {
		return nil, errors.New("身份数据库未初始化")
	}
	code := strings.TrimSpace(customCode)
	if code == "" {
		rnd, err := randomHexToken(8)
		if err != nil {
			return nil, err
		}
		code = "SKR-" + strings.ToUpper(rnd)
	}
	if !validInviteCodeRE.MatchString(code) {
		return nil, errors.New("邀请码仅允许 6~64 位字母、数字、下划线或短横线")
	}
	if maxUses <= 0 {
		maxUses = 1
	}

	now := time.Now().UTC()
	var expPtr *time.Time
	var expArg any
	if ttl > 0 {
		exp := now.Add(ttl)
		expPtr = &exp
		expArg = exp.Format("2006-01-02 15:04:05.000000")
	}
	var createdByArg any
	if strings.TrimSpace(createdBy) != "" {
		createdByArg = strings.TrimSpace(createdBy)
	}

	err := s.withPlatformOperationAudit(ctx, "platform_invite.create", func(exec operationExec) error {
		_, err := exec(ctx, `
			INSERT INTO invite_codes (code, created_by, max_uses, used_count, expires_at, disabled, created_at)
			VALUES (?, ?, ?, 0, ?, FALSE, ?)
		`, code, createdByArg, maxUses, expArg, now.Format("2006-01-02 15:04:05.000000"))
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("创建邀请码失败: %w", err)
	}
	return &InviteCode{
		Code:      code,
		CreatedBy: strings.TrimSpace(createdBy),
		MaxUses:   maxUses,
		UsedCount: 0,
		ExpiresAt: expPtr,
		Disabled:  false,
		CreatedAt: now,
	}, nil
}

// ListInviteCodes 列出全部平台邀请码（仅限 platform_owner 控制台使用）。
func (s *Service) ListInviteCodes(ctx context.Context) ([]InviteCode, error) {
	rows, err := s.platform.Raw().QueryContext(ctx, `
		SELECT code, COALESCE(created_by, ''), max_uses, used_count, CAST(expires_at AS CHAR), disabled, CAST(created_at AS CHAR)
		FROM invite_codes
		ORDER BY created_at DESC
		LIMIT 200
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []InviteCode
	for rows.Next() {
		var item InviteCode
		var expNull sql.NullString
		var createdRaw string
		if err := rows.Scan(&item.Code, &item.CreatedBy, &item.MaxUses, &item.UsedCount, &expNull, &item.Disabled, &createdRaw); err != nil {
			return nil, err
		}
		if expNull.Valid && strings.TrimSpace(expNull.String) != "" {
			if t, ok := parseDBTime(expNull.String); ok {
				item.ExpiresAt = &t
			}
		}
		if t, ok := parseDBTime(createdRaw); ok {
			item.CreatedAt = t
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// DisableInviteCode 停用指定邀请码。
func (s *Service) DisableInviteCode(ctx context.Context, code string) error {
	return s.withPlatformOperationAudit(ctx, "platform_invite.disable", func(exec operationExec) error {
		res, err := exec(ctx, `UPDATE invite_codes SET disabled = TRUE WHERE code = ?`, strings.TrimSpace(code))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrInvalidInviteCode
		}
		return nil
	})
}

// RegisterWithInvite retains the invitation-only contract for existing callers.
func (s *Service) RegisterWithInvite(ctx context.Context, inviteCode, username, displayName, password, tenantName, locale, clientIP, userAgent string) (*SessionTokens, error) {
	return s.RegisterLocal(ctx, inviteCode, username, displayName, password, tenantName, locale, clientIP, userAgent, false)
}

func (s *Service) RegisterLocal(ctx context.Context, inviteCode, username, displayName, password, tenantName, locale, clientIP, userAgent string, allowPublic bool) (*SessionTokens, error) {
	inviteCode = strings.TrimSpace(inviteCode)
	username = strings.ToLower(strings.TrimSpace(username))
	var publicIP *string
	if inviteCode == "" {
		if !allowPublic {
			return nil, ErrInvalidInviteCode
		}
		// Skip the password hash when closed. Admission checks again under lock.
		policy, err := s.RegistrationPolicy(ctx)
		if err != nil {
			return nil, err
		}
		if !policy.Public {
			return nil, ErrInvalidInviteCode
		}
		publicIP = &clientIP
	}
	if !validUsernameRE.MatchString(username) {
		return nil, ErrInvalidUsername
	}
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = username
	}
	tenantName = strings.TrimSpace(tenantName)
	if tenantName == "" {
		tenantName = displayName
	}
	locale = strings.TrimSpace(locale)
	if locale == "" {
		locale = "zh-CN"
	}

	tx, err := s.beginRegistration(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	now := time.Now().UTC()
	nowStr := now.Format("2006-01-02 15:04:05.000000")

	if err := s.admitRegistration(ctx, tx, inviteCode, publicIP, now); err != nil {
		return nil, err
	}

	// 2. 检查用户名唯一性。
	var existing int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM platform_users WHERE username = ?`, username).Scan(&existing); err != nil {
		return nil, err
	}
	if existing > 0 {
		return nil, ErrUsernameTaken
	}

	// 3. 创建独立租户 + 默认社区 + 平台用户 + 本地密码身份 + tenant_owner 绑定。
	tenantID := database.NewUUIDv7Hex()
	userID := database.NewUUIDv7Hex()
	identityID := database.NewUUIDv7Hex()
	if err := createPersonalTenant(ctx, tx, tenantID, username, tenantName, locale, nowStr); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO platform_users (id, username, display_name, status, locale, timezone, is_platform_owner, created_at, updated_at)
		 VALUES (?, ?, ?, 'active', ?, 'UTC', FALSE, ?, ?)`,
		userID, username, displayName, locale, nowStr, nowStr,
	); err != nil {
		if registrationDBError(err, 1062) {
			return nil, ErrUsernameTaken
		}
		return nil, fmt.Errorf("创建平台用户失败: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO user_identities (id, user_id, provider, subject, secret_hash, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		identityID, userID, ProviderLocalPassword, username, hash, nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("创建本地密码身份失败: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO tenant_members (tenant_id, user_id, role, status, created_at, updated_at)
		 VALUES (?, ?, ?, 'active', ?, ?)`,
		tenantID, userID, tenant.RoleTenantOwner, nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("绑定租户所有者失败: %w", err)
	}

	if publicIP != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO billing_accounts (tenant_id) VALUES (?)`, tenantID); err != nil {
			return nil, err
		}
	}
	principal := Principal{
		UserID:          userID,
		Username:        username,
		DisplayName:     displayName,
		TenantID:        tenantID,
		Roles:           []string{tenant.RoleTenantOwner},
		IsPlatformOwner: false,
		Locale:          locale,
	}
	sess, err := issueSessionWith(ctx, tx, principal, clientIP, userAgent)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return sess, nil
}

func consumeInvite(ctx context.Context, tx *sql.Tx, code, now string) error {
	result, err := tx.ExecContext(ctx, `UPDATE invite_codes SET used_count = used_count + 1
		WHERE code = ? AND disabled = FALSE AND used_count < max_uses AND (expires_at IS NULL OR expires_at > ?)`, code, now)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrInvalidInviteCode
	}
	return nil
}

func createPersonalTenant(ctx context.Context, tx *sql.Tx, tenantID, username, tenantName, locale, nowStr string) error {
	tenantSlug := username + "-" + tenantID[len(tenantID)-6:]
	//nolint:tenantsql // 平台控制面创建新注册租户
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO tenants (id, slug, name, status, default_locale, timezone, created_at, updated_at)
		 VALUES (?, ?, ?, 'active', ?, 'UTC', ?, ?)`,
		tenantID, tenantSlug, tenantName, locale, nowStr, nowStr,
	); err != nil {
		return fmt.Errorf("创建租户失败: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO communities (id, tenant_id, slug, name, locale, telegram_admin_sync_policy, created_at, updated_at)
		 VALUES (?, ?, 'default', ?, ?, ?, ?, ?)`,
		database.NewUUIDv7Hex(), tenantID, tenantName, locale, string(tenant.AdminSyncModerator), nowStr, nowStr,
	); err != nil {
		return fmt.Errorf("创建默认社区失败: %w", err)
	}
	return nil
}
