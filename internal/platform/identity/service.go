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
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	ProviderLocalPassword = "local_password"
	ProviderTelegramOIDC  = "telegram_oidc"

	AccessTokenTTL  = 15 * time.Minute    // RFC §2.5 短期访问令牌
	RefreshTokenTTL = 14 * 24 * time.Hour // 14 天可轮换刷新期
)

var (
	ErrInvalidCredentials = errors.New("用户名或密码错误")
	ErrAlreadyInitialized = errors.New("平台本地管理员账户已完成初始化")
	ErrInvalidUsername    = errors.New("用户名仅允许 3~32 位字母、数字、下划线或短横线")
	ErrSessionInvalid     = errors.New("会话无效、已过期或已注销")
	// ErrNoTenantMembership 表示平台账号当前不属于任何有效租户（成员关系被移除、租户被删除或尚未初始化）。
	// 账号权限一律失败关闭，绝不回退为默认租户 tenant_owner。
	ErrNoTenantMembership = errors.New("账户未关联任何有效租户，请联系租户管理员或平台所有者")

	validUsernameRE = regexp.MustCompile(`^[A-Za-z0-9_-]{3,32}$`)
)

// Principal 表示通过平台统一认证后的请求主体身份。
type Principal struct {
	UserID          string   `json:"user_id"`
	Username        string   `json:"username"`
	DisplayName     string   `json:"display_name"`
	TenantID        string   `json:"tenant_id"`
	Roles           []string `json:"roles"`
	IsPlatformOwner bool     `json:"is_platform_owner"`
	Locale          string   `json:"locale"`
	SessionID       string   `json:"session_id,omitempty"`
	CSRFToken       string   `json:"csrf_token,omitempty"`
}

// SessionTokens 是登录/刷新成功后签发的明文高熵令牌对（仅返回给 Set-Cookie，库中只存 SHA-256 哈希）。
type SessionTokens struct {
	SessionID    string
	AccessToken  string
	RefreshToken string
	CSRFToken    string
	AccessUntil  time.Time
	RefreshUntil time.Time
	Principal    Principal
}

// Service 提供平台统一用户、本地 Argon2id 密码与可撤销会话管理（使用显式 PlatformDB）。
type Service struct {
	platform *database.PlatformDB
	dialect  database.Dialect
}

// NewService 构造统一身份认证服务。
func NewService(platform *database.PlatformDB, dialect database.Dialect) *Service {
	if dialect == "" {
		dialect = database.DialectMySQL
	}
	return &Service{platform: platform, dialect: dialect}
}

// HasLocalAdmin 判断是否已存在至少一个 local_password 管理员身份（用于自部署首次启动引导）。
func (s *Service) HasLocalAdmin(ctx context.Context) (bool, error) {
	if s == nil || s.platform == nil || s.platform.Raw() == nil {
		return false, nil
	}
	var count int
	err := s.platform.Raw().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM user_identities ui JOIN platform_users u ON u.id=ui.user_id WHERE ui.provider = ? AND u.is_platform_owner = TRUE`,
		ProviderLocalPassword,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// SetupLocalAdmin 执行自部署首次引导：创建平台超级管理员并绑定至默认租户（幂等防并发重复初始化）。
func (s *Service) SetupLocalAdmin(ctx context.Context, username, displayName, password string) (*Principal, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if !validUsernameRE.MatchString(username) {
		return nil, ErrInvalidUsername
	}
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = username
	}
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}

	exists, err := s.HasLocalAdmin(ctx)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, ErrAlreadyInitialized
	}

	tx, err := s.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	// Serialize concurrent bootstrap requests on the default tenant that V1 seeds.
	// SQLite acquires its single writer reservation before checking the owner count.
	if s.dialect == database.DialectMySQL {
		var id string
		//nolint:tenantsql // 平台首次初始化只锁定默认租户
		if err := tx.QueryRowContext(ctx, `SELECT id FROM tenants WHERE id=? FOR UPDATE`, tenant.DefaultTenantID).Scan(&id); err != nil {
			return nil, err
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE platform_users SET updated_at=updated_at WHERE id=?`, tenant.DefaultTenantID); err != nil {
		return nil, err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_identities ui JOIN platform_users u ON u.id=ui.user_id WHERE ui.provider = ? AND u.is_platform_owner = TRUE`, ProviderLocalPassword).Scan(&count); err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, ErrAlreadyInitialized
	}

	userID := database.NewUUIDv7Hex()
	identityID := database.NewUUIDv7Hex()
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO platform_users (id, username, display_name, status, locale, timezone, is_platform_owner, created_at, updated_at)
		 VALUES (?, ?, ?, 'active', 'zh-CN', 'UTC', TRUE, ?, ?)`,
		userID, username, displayName, now, now,
	); err != nil {
		return nil, fmt.Errorf("创建平台用户失败: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO user_identities (id, user_id, provider, subject, secret_hash, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		identityID, userID, ProviderLocalPassword, username, hash, now, now,
	); err != nil {
		return nil, fmt.Errorf("绑定本地密码身份失败: %w", err)
	}
	// 绑定为默认租户 tenant_owner。
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO tenant_members (tenant_id, user_id, role, status, created_at, updated_at)
		 VALUES (?, ?, ?, 'active', ?, ?)`,
		tenant.DefaultTenantID, userID, tenant.RoleTenantOwner, now, now,
	); err != nil {
		return nil, fmt.Errorf("绑定默认租户成员失败: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Principal{
		UserID:          userID,
		Username:        username,
		DisplayName:     displayName,
		TenantID:        tenant.DefaultTenantID,
		Roles:           []string{tenant.RolePlatformOwner, tenant.RoleTenantOwner},
		IsPlatformOwner: true,
		Locale:          "zh-CN",
	}, nil
}

// LoginWithPassword 验证用户名与 Argon2id 密码并签发可撤销会话令牌。
func (s *Service) LoginWithPassword(ctx context.Context, username, password, clientIP, userAgent string) (*SessionTokens, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if username == "" || password == "" {
		return nil, ErrInvalidCredentials
	}
	var userID, displayName, status, locale, secretHash string
	var isOwner bool
	err := s.platform.Raw().QueryRowContext(ctx, `
		SELECT u.id, u.display_name, u.status, u.locale, u.is_platform_owner, ui.secret_hash
		FROM user_identities ui
		JOIN platform_users u ON u.id = ui.user_id
		WHERE ui.provider = ? AND ui.subject = ?
	`, ProviderLocalPassword, username).Scan(&userID, &displayName, &status, &locale, &isOwner, &secretHash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInvalidCredentials
		}
		return nil, err
	}
	if status != "active" {
		return nil, ErrInvalidCredentials
	}
	ok, err := VerifyPassword(password, secretHash)
	if err != nil || !ok {
		return nil, ErrInvalidCredentials
	}

	// 密码校验通过后才解析主租户；账号不属于任何有效租户时拒绝签发会话（失败关闭）。
	tenantID, role, err := s.resolveMembership(ctx, userID, "")
	if err != nil {
		return nil, err
	}
	roles := buildRoles(role, isOwner)
	principal := Principal{
		UserID:          userID,
		Username:        username,
		DisplayName:     displayName,
		TenantID:        tenantID,
		Roles:           roles,
		IsPlatformOwner: isOwner,
		Locale:          locale,
	}
	return s.issueSession(ctx, principal, clientIP, userAgent)
}

// VerifyAccessSession 验证 HttpOnly Cookie 中的访问令牌，返回 Principal。
func (s *Service) VerifyAccessSession(ctx context.Context, rawAccessToken string) (*Principal, error) {
	tok := strings.TrimSpace(rawAccessToken)
	if tok == "" || s == nil || s.platform == nil || s.platform.Raw() == nil {
		return nil, ErrSessionInvalid
	}
	hash := sha256Hex(tok)
	var sessID, userID, tenantID, csrfToken, accessUntilRaw string
	var username, displayName, locale, role string
	var isOwner bool
	err := s.platform.Raw().QueryRowContext(ctx, `
		SELECT s.id,s.user_id,s.tenant_id,s.csrf_token,CAST(s.access_until AS CHAR),
		       u.username,u.display_name,u.locale,u.is_platform_owner,m.role
		FROM auth_sessions s
		JOIN platform_users u ON u.id=s.user_id AND u.status='active'
		JOIN tenant_members m ON m.tenant_id=s.tenant_id AND m.user_id=s.user_id AND m.status='active'
		JOIN tenants t ON t.id=s.tenant_id AND t.status IN ('active','cooling')
		WHERE s.access_hash=? AND s.revoked_at IS NULL
	`, hash).Scan(&sessID, &userID, &tenantID, &csrfToken, &accessUntilRaw, &username, &displayName, &locale, &isOwner, &role)
	if err != nil {
		return nil, ErrSessionInvalid
	}
	until, ok := parseDBTime(accessUntilRaw)
	if !ok || time.Now().UTC().After(until) {
		return nil, ErrSessionInvalid
	}

	return &Principal{
		UserID:          userID,
		Username:        username,
		DisplayName:     displayName,
		TenantID:        tenantID,
		Roles:           buildRoles(role, isOwner),
		IsPlatformOwner: isOwner,
		Locale:          locale,
		SessionID:       sessID,
		CSRFToken:       csrfToken,
	}, nil
}

// RevokeAccessSession 吊销指定会话（单端登出）。
func (s *Service) RevokeAccessSession(ctx context.Context, rawAccessToken string) error {
	return s.RevokePresentedSessions(ctx, rawAccessToken, "")
}

// RevokePresentedSessions also accepts the refresh token when the browser has
// already expired the access cookie. Only digests are sent to the database.
func (s *Service) RevokePresentedSessions(ctx context.Context, rawAccessToken, rawRefreshToken string) error {
	access, refresh := strings.TrimSpace(rawAccessToken), strings.TrimSpace(rawRefreshToken)
	if access == "" && refresh == "" || s == nil || s.platform == nil || s.platform.Raw() == nil {
		return nil
	}
	var accessHash, refreshHash any
	if access != "" {
		accessHash = sha256Hex(access)
	}
	if refresh != "" {
		refreshHash = sha256Hex(refresh)
	}
	if action := sessionAuditAction(ctx); action != "" {
		return s.revokeAuditedSessions(ctx, action, "(s.access_hash = ? OR s.refresh_hash = ?)", accessHash, refreshHash)
	}
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
	_, err := s.platform.Raw().ExecContext(ctx,
		`UPDATE auth_sessions SET revoked_at = ? WHERE revoked_at IS NULL AND (access_hash = ? OR refresh_hash = ?)`,
		now, accessHash, refreshHash,
	)
	return err
}

// RevokeAllUserSessions 吊销该用户全部端会话（全端强制下线）。
func (s *Service) RevokeAllUserSessions(ctx context.Context, userID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" || s == nil || s.platform == nil || s.platform.Raw() == nil {
		return nil
	}
	if action := sessionAuditAction(ctx); action != "" {
		return s.revokeAuditedSessions(ctx, action, "s.user_id = ?", userID)
	}
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
	_, err := s.platform.Raw().ExecContext(ctx,
		`UPDATE auth_sessions SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`,
		now, userID,
	)
	return err
}

func (s *Service) issueSession(ctx context.Context, principal Principal, clientIP, userAgent string) (*SessionTokens, error) {
	tx, err := s.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.lockTenantStatus(ctx, tx, principal.TenantID, true); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNoTenantMembership
		}
		return nil, err
	}
	if err := s.readSessionRoles(ctx, tx, &principal); err != nil {
		return nil, err
	}
	tokens, err := issueSessionWith(ctx, tx, principal, clientIP, userAgent)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return tokens, nil
}

func (s *Service) readSessionRoles(ctx context.Context, tx *sql.Tx, principal *Principal) error {
	var role string
	err := tx.QueryRowContext(ctx, s.locked(`SELECT m.role,u.is_platform_owner FROM tenant_members m JOIN platform_users u ON u.id=m.user_id
		WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND u.status='active'`), principal.TenantID, principal.UserID).Scan(&role, &principal.IsPlatformOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoTenantMembership
	}
	if err != nil {
		return err
	}
	principal.Roles = buildRoles(role, principal.IsPlatformOwner)
	return nil
}

// The caller holds the target tenant's row lock, or created it in this transaction.
func issueSessionWith(ctx context.Context, tx *sql.Tx, principal Principal, clientIP, userAgent string) (*SessionTokens, error) {
	accessTok, err := randomURLToken(32)
	if err != nil {
		return nil, err
	}
	refreshTok, err := randomURLToken(32)
	if err != nil {
		return nil, err
	}
	csrfTok, err := randomHexToken(16)
	if err != nil {
		return nil, err
	}

	sessID := database.NewUUIDv7Hex()
	now := time.Now().UTC()
	accessUntil := now.Add(AccessTokenTTL)
	refreshUntil := now.Add(RefreshTokenTTL)
	if len(userAgent) > 255 {
		userAgent = userAgent[:255]
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO auth_sessions
			(id, user_id, tenant_id, access_hash, refresh_hash, csrf_token, client_ip, user_agent, access_until, refresh_until, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		sessID, principal.UserID, principal.TenantID,
		sha256Hex(accessTok), sha256Hex(refreshTok), csrfTok,
		clientIP, userAgent,
		accessUntil.Format("2006-01-02 15:04:05.000000"),
		refreshUntil.Format("2006-01-02 15:04:05.000000"),
		now.Format("2006-01-02 15:04:05.000000"),
	)
	if err != nil {
		return nil, fmt.Errorf("写入会话失败: %w", err)
	}
	if err := auditIssuedSession(ctx, tx, principal, sessID); err != nil {
		return nil, err
	}

	principal.SessionID = sessID
	principal.CSRFToken = csrfTok
	return &SessionTokens{
		SessionID:    sessID,
		AccessToken:  accessTok,
		RefreshToken: refreshTok,
		CSRFToken:    csrfTok,
		AccessUntil:  accessUntil,
		RefreshUntil: refreshUntil,
		Principal:    principal,
	}, nil
}

// resolveMembership 解析平台账号的有效租户成员关系（RFC §4.2.1 Fail-Closed）：
//
//   - tenantID 非空：必须在可访问租户内持有 active 成员关系；
//   - tenantID 为空：取最早加入的可访问租户作为会话主租户。
//
// 没有任何有效成员关系时返回 ErrNoTenantMembership，数据库错误原样上抛；
// 任何情况下都不会回退为默认租户的 tenant_owner。
func (s *Service) resolveMembership(ctx context.Context, userID, tenantID string) (resolvedTenantID, role string, err error) {
	if s == nil || s.platform == nil || s.platform.Raw() == nil {
		return "", "", ErrNoTenantMembership
	}
	return readSessionMembership(ctx, s.platform.Raw(), userID, tenantID)
}

type membershipReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readSessionMembership(ctx context.Context, q membershipReader, userID, tenantID string) (resolvedTenantID, role string, err error) {
	query := `SELECT m.tenant_id,m.role FROM tenant_members m
		JOIN tenants t ON t.id=m.tenant_id AND t.status IN ('active','cooling')
		WHERE m.user_id=? AND m.status='active'`
	args := []any{strings.TrimSpace(userID)}
	if tenantID = strings.TrimSpace(tenantID); tenantID != "" {
		query += " AND m.tenant_id=?"
		args = append(args, tenantID)
	}
	err = q.QueryRowContext(ctx, query+" ORDER BY m.created_at,m.tenant_id LIMIT 1", args...).Scan(&resolvedTenantID, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNoTenantMembership
	}
	if err != nil {
		return "", "", err
	}
	return resolvedTenantID, role, nil
}

func (s *Service) tenantOfAccess(ctx context.Context, accessHash string) (string, error) {
	var tenantID string
	err := s.platform.Raw().QueryRowContext(ctx,
		`SELECT tenant_id FROM auth_sessions WHERE access_hash=? AND revoked_at IS NULL AND access_until>?`,
		accessHash, teamNow()).Scan(&tenantID)
	return tenantID, err
}

func buildRoles(tenantRole string, isPlatformOwner bool) []string {
	roles := make([]string, 0, 2)
	if isPlatformOwner {
		roles = append(roles, tenant.RolePlatformOwner)
	}
	if tenantRole != "" && tenantRole != tenant.RolePlatformOwner {
		roles = append(roles, tenantRole)
	}
	return roles
}

func randomURLToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func randomHexToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func sha256Hex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func parseDBTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
