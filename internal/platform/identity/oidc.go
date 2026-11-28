// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var ErrTelegramAlreadyLinked = errors.New("该平台账号或 Telegram 身份已有关联")

// TelegramOIDCProfile contains claims from a signature-, audience- and nonce-verified ID token.
// IsPlatformOwner is determined by local administrator configuration.
type TelegramOIDCProfile struct {
	TelegramID      int64
	Subject         string
	Username        string
	DisplayName     string
	IsPlatformOwner bool
	Locale          string
}

type telegramMetadata struct {
	Subject  string `json:"oidc_sub"`
	Username string `json:"tg_username"`
}

type oidcAccount struct {
	Principal
	local    bool
	metadata telegramMetadata
}

func (s *Service) locked(query string) string {
	if s.dialect == database.DialectMySQL {
		return query + " FOR UPDATE"
	}
	return query
}

func (s *Service) telegramAccount(ctx context.Context, tx *sql.Tx, profile TelegramOIDCProfile) (*oidcAccount, error) {
	var a oidcAccount
	var status string
	var meta sql.NullString
	err := tx.QueryRowContext(ctx, s.locked(`SELECT u.id, u.username, u.display_name, u.locale, u.status, u.is_platform_owner, tg.metadata,
		EXISTS (SELECT 1 FROM user_identities pw WHERE pw.user_id=u.id AND pw.provider=?)
		FROM user_identities tg JOIN platform_users u ON u.id=tg.user_id
		WHERE tg.provider=? AND tg.subject=?`), ProviderLocalPassword, ProviderTelegramOIDC, strconv.FormatInt(profile.TelegramID, 10)).
		Scan(&a.UserID, &a.Username, &a.DisplayName, &a.Locale, &status, &a.IsPlatformOwner, &meta, &a.local)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if status != "active" {
		return nil, ErrInvalidCredentials
	}
	if meta.Valid {
		if err := json.Unmarshal([]byte(meta.String), &a.metadata); err != nil {
			return nil, err
		}
	}
	if a.metadata.Subject != "" && a.metadata.Subject != profile.Subject {
		return nil, ErrInvalidCredentials
	}
	return &a, nil
}

func telegramMeta(profile TelegramOIDCProfile) string {
	b, _ := json.Marshal(telegramMetadata{Subject: profile.Subject, Username: profile.Username})
	return string(b)
}

// ResolveTelegramLogin retains the invitation-only identity lookup for existing callers.
func (s *Service) ResolveTelegramLogin(ctx context.Context, profile TelegramOIDCProfile, invite string) (*Principal, error) {
	tx, err := s.beginRegistration(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := s.resolveTelegramLogin(ctx, tx, profile, invite, nil)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return p, nil
}

// TelegramConsoleSession issues the session atomically with the new personal
// tenant. Returning and linked identities do not consume registration capacity.
func (s *Service) TelegramConsoleSession(ctx context.Context, profile TelegramOIDCProfile, invite, clientIP, agent string, allowPublic bool) (*SessionTokens, error) {
	for attempt := 0; ; attempt++ {
		tokens, err := s.telegramConsoleSession(ctx, profile, invite, clientIP, agent, allowPublic)
		// Concurrent callbacks for the same newly verified identity race on
		// the unique subject. Re-read the committed identity after rollback.
		if attempt == 0 && (registrationDBError(err, 1062) || registrationDBError(err, 1213)) {
			continue
		}
		return tokens, err
	}
}

func (s *Service) telegramConsoleSession(ctx context.Context, profile TelegramOIDCProfile, invite, clientIP, agent string, allowPublic bool) (*SessionTokens, error) {
	tx, err := s.beginRegistration(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var publicIP *string
	if allowPublic {
		publicIP = &clientIP
	}
	p, err := s.resolveTelegramLogin(ctx, tx, profile, invite, publicIP)
	if err != nil {
		return nil, err
	}
	if err := s.lockTenantStatus(ctx, tx, p.TenantID, true); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNoTenantMembership
		}
		return nil, err
	}
	if err := s.readSessionRoles(ctx, tx, p); err != nil {
		return nil, err
	}
	tokens, err := issueSessionWith(ctx, tx, *p, clientIP, agent)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return tokens, nil
}

func (s *Service) resolveTelegramLogin(ctx context.Context, tx *sql.Tx, profile TelegramOIDCProfile, invite string, publicIP *string) (*Principal, error) {
	if profile.TelegramID <= 0 || profile.Subject == "" {
		return nil, ErrInvalidCredentials
	}
	subject := strconv.FormatInt(profile.TelegramID, 10)
	display := strings.TrimSpace(profile.DisplayName)
	if display == "" {
		display = "Telegram " + subject
	}
	if r := []rune(display); len(r) > 128 {
		display = string(r[:128])
	}
	if profile.Locale == "" {
		profile.Locale = "zh-CN"
	}
	instant := time.Now().UTC()
	now := instant.Format("2006-01-02 15:04:05.000000")
	a, err := s.telegramAccount(ctx, tx, profile)
	if err != nil {
		return nil, err
	}
	needsMembership := a == nil
	if a == nil {
		a = &oidcAccount{Principal: Principal{UserID: database.NewUUIDv7Hex(), Username: "telegram." + subject, Locale: profile.Locale, IsPlatformOwner: profile.IsPlatformOwner}}
		if _, err = tx.ExecContext(ctx, `INSERT INTO platform_users (id, username, display_name, status, locale, timezone, is_platform_owner, created_at, updated_at)
			VALUES (?, ?, ?, 'active', ?, 'UTC', ?, ?, ?)`, a.UserID, a.Username, display, a.Locale, a.IsPlatformOwner, now, now); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO user_identities (id, user_id, provider, subject, secret_hash, metadata, created_at, updated_at) VALUES (?,?,?,?, '', ?,?,?)`,
			database.NewUUIDv7Hex(), a.UserID, ProviderTelegramOIDC, subject, telegramMeta(profile), now, now); err != nil {
			return nil, err
		}
	} else {
		var role string
		a.TenantID, role, err = readSessionMembership(ctx, tx, a.UserID, "")
		if err != nil {
			return nil, err
		}
		// An older Wiki sync created a default-tenant analyst for every public reader.
		// Only that exact record may be replaced. Revoked memberships are never recreated.
		if !a.local && a.TenantID == tenant.DefaultTenantID && role == tenant.RoleAnalyst && !a.IsPlatformOwner && a.metadata.Subject == "" {
			if _, err = tx.ExecContext(ctx, `DELETE FROM tenant_members WHERE user_id=? AND tenant_id=? AND role=? AND status='active'`, a.UserID, a.TenantID, tenant.RoleAnalyst); err != nil {
				return nil, err
			}
			a.IsPlatformOwner = profile.IsPlatformOwner
			needsMembership = true
		} else if !a.local && a.IsPlatformOwner && !profile.IsPlatformOwner {
			return nil, ErrInvalidCredentials
		}
		a.Roles = buildRoles(role, a.IsPlatformOwner)
		if _, err = tx.ExecContext(ctx, `UPDATE user_identities SET metadata=?, updated_at=? WHERE user_id=? AND provider=? AND subject=?`, telegramMeta(profile), now, a.UserID, ProviderTelegramOIDC, subject); err != nil {
			return nil, err
		}
	}
	if !a.local {
		a.DisplayName = display
		if _, err = tx.ExecContext(ctx, `UPDATE platform_users SET display_name=?, is_platform_owner=?, updated_at=? WHERE id=?`, display, a.IsPlatformOwner, now, a.UserID); err != nil {
			return nil, err
		}
	}
	if needsMembership {
		a.TenantID = tenant.DefaultTenantID
		if !a.IsPlatformOwner {
			if err := s.admitRegistration(ctx, tx, invite, publicIP, instant); err != nil {
				return nil, err
			}
			a.TenantID = database.NewUUIDv7Hex()
			if err := createPersonalTenant(ctx, tx, a.TenantID, "tg-"+subject, display, a.Locale, now); err != nil {
				return nil, err
			}
			if publicIP != nil && strings.TrimSpace(invite) == "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO billing_accounts (tenant_id) VALUES (?)`, a.TenantID); err != nil {
					return nil, err
				}
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO tenant_members (tenant_id, user_id, role, status, created_at, updated_at) VALUES (?, ?, ?, 'active', ?, ?)`, a.TenantID, a.UserID, tenant.RoleTenantOwner, now, now); err != nil {
			return nil, err
		}
		a.Roles = buildRoles(tenant.RoleTenantOwner, a.IsPlatformOwner)
	}
	return &a.Principal, nil
}

// LinkTelegram requires proof of both identities. The initiating local session is checked again
// inside the write transaction so logout or membership removal cancels a pending link.
func (s *Service) LinkTelegram(ctx context.Context, sessionID, accessToken string, profile TelegramOIDCProfile) error {
	if profile.TelegramID <= 0 || profile.Subject == "" || sessionID == "" || accessToken == "" {
		return ErrInvalidCredentials
	}
	hash := sha256Hex(accessToken)
	tenantID, err := s.tenantOfAccess(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSessionInvalid
	}
	if err != nil {
		return err
	}
	tx, err := s.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.lockTenantStatus(ctx, tx, tenantID, true); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSessionInvalid
		}
		return err
	}
	var userID string
	var owner bool
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
	err = tx.QueryRowContext(ctx, s.locked(`SELECT u.id, u.is_platform_owner FROM platform_users u
		JOIN auth_sessions s ON s.user_id=u.id JOIN tenant_members m ON m.user_id=u.id AND m.tenant_id=s.tenant_id
		WHERE s.id=? AND s.access_hash=? AND s.tenant_id=? AND s.revoked_at IS NULL AND s.access_until>?
		AND u.status='active' AND m.status='active'
		AND EXISTS (SELECT 1 FROM user_identities pw WHERE pw.user_id=u.id AND pw.provider=?)`), sessionID, hash, tenantID, now, ProviderLocalPassword).Scan(&userID, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSessionInvalid
	}
	if err != nil {
		return err
	}
	if profile.IsPlatformOwner && !owner {
		return ErrTelegramAlreadyLinked
	}
	subject := strconv.FormatInt(profile.TelegramID, 10)
	var current string
	err = tx.QueryRowContext(ctx, s.locked(`SELECT subject FROM user_identities WHERE user_id=? AND provider=? LIMIT 1`), userID, ProviderTelegramOIDC).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if current != "" && current != subject {
		return ErrTelegramAlreadyLinked
	}
	a, err := s.telegramAccount(ctx, tx, profile)
	if err != nil {
		return err
	}
	if a == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO user_identities (id,user_id,provider,subject,metadata,created_at,updated_at) VALUES (?,?,?,?,?,?,?)`, database.NewUUIDv7Hex(), userID, ProviderTelegramOIDC, subject, telegramMeta(profile), now, now)
	} else if a.UserID == userID {
		_, err = tx.ExecContext(ctx, `UPDATE user_identities SET metadata=?, updated_at=? WHERE provider=? AND subject=? AND user_id=?`, telegramMeta(profile), now, ProviderTelegramOIDC, subject, userID)
	} else {
		// The legacy reader mirror has no console sessions, other identities, or private tenants.
		// It may be claimed only by the Telegram subject's verified holder.
		if a.Username != "tg_"+subject || a.local || a.IsPlatformOwner || a.metadata.Subject != "" {
			return ErrTelegramAlreadyLinked
		}
		result, e := tx.ExecContext(ctx, `DELETE FROM tenant_members WHERE user_id=? AND tenant_id=? AND role=? AND status='active'
			AND NOT EXISTS (SELECT 1 FROM auth_sessions WHERE user_id=?)`, a.UserID, tenant.DefaultTenantID, tenant.RoleAnalyst, a.UserID)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return e
		}
		if n != 1 {
			return ErrTelegramAlreadyLinked
		}
		var remaining int
		if e := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tenant_members WHERE user_id=?`, a.UserID).Scan(&remaining); e != nil {
			return e
		}
		if remaining != 0 {
			return ErrTelegramAlreadyLinked
		}
		_, err = tx.ExecContext(ctx, `UPDATE user_identities SET user_id=?, metadata=?, updated_at=? WHERE provider=? AND subject=? AND user_id=?`, userID, telegramMeta(profile), now, ProviderTelegramOIDC, subject, a.UserID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ConfiguredOwnerID returns the configuration-managed Telegram owner, if this is an OIDC-only owner.
func (s *Service) ConfiguredOwnerID(ctx context.Context, userID string) (int64, error) {
	var local bool
	var subject sql.NullString
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM user_identities WHERE user_id=? AND provider=?),
		(SELECT subject FROM user_identities WHERE user_id=? AND provider=? LIMIT 1)`, userID, ProviderLocalPassword, userID, ProviderTelegramOIDC).Scan(&local, &subject)
	if err != nil || local {
		return 0, err
	}
	id, err := strconv.ParseInt(subject.String, 10, 64)
	if err != nil || id <= 0 {
		return 0, ErrInvalidCredentials
	}
	return id, nil
}

func (s *Service) IssueSessionForPrincipal(ctx context.Context, principal Principal, clientIP, userAgent string) (*SessionTokens, error) {
	return s.issueSession(ctx, principal, clientIP, userAgent)
}

func (s *Service) CanLinkTelegram(ctx context.Context, userID string) (bool, error) {
	var allowed bool
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM user_identities WHERE user_id=? AND provider=?)
		AND NOT EXISTS (SELECT 1 FROM user_identities WHERE user_id=? AND provider=?)`, userID, ProviderLocalPassword, userID, ProviderTelegramOIDC).Scan(&allowed)
	return allowed, err
}

// ConfirmLocalPassword requires fresh proof before adding another way to sign in.
func (s *Service) ConfirmLocalPassword(ctx context.Context, userID, password string) error {
	if password == "" {
		return ErrInvalidCredentials
	}
	var hash string
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT secret_hash FROM user_identities WHERE user_id=? AND provider=?`, userID, ProviderLocalPassword).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidCredentials
	}
	if err != nil {
		return err
	}
	ok, err := VerifyPassword(password, hash)
	if err != nil || !ok {
		return ErrInvalidCredentials
	}
	return nil
}
