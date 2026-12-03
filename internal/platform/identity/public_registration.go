// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package identity

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/go-sql-driver/mysql"
)

const (
	registrationsPerNetwork = 3
	registrationsPerHour    = 100
)

var (
	ErrSignupLimited             = errors.New("本小时公开注册名额已用完，请稍后再试或使用邀请码")
	ErrRegistrationPolicyChanged = errors.New("注册策略已更新，请刷新后重试")
)

// A missing Telegram identity must not gap-lock unrelated first-time Telegram
// sign-ins. Uniqueness protects the identity, while the policy and invite rows
// are explicitly locked regardless of isolation level.
func (s *Service) beginRegistration(ctx context.Context) (*sql.Tx, error) {
	if s.dialect == database.DialectMySQL {
		return s.platform.Raw().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	}
	return s.platform.Raw().BeginTx(ctx, nil)
}

func registrationDBError(err error, number uint16) bool {
	var dbErr *mysql.MySQLError
	return errors.As(err, &dbErr) && dbErr.Number == number
}

type RegistrationPolicy struct {
	Public   bool  `json:"public_enabled"`
	Revision int64 `json:"revision"`
}

func (s *Service) RegistrationPolicy(ctx context.Context) (RegistrationPolicy, error) {
	var p RegistrationPolicy
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT public_enabled, revision FROM platform_registration_policy WHERE id=1`).Scan(&p.Public, &p.Revision)
	return p, err
}

func (s *Service) SetRegistrationPolicy(ctx context.Context, enabled bool, revision int64) (RegistrationPolicy, error) {
	err := s.withPlatformOperationAudit(ctx, "platform_registration.update", func(exec operationExec) error {
		res, err := exec(ctx, `UPDATE platform_registration_policy SET public_enabled=?, revision=revision+1 WHERE id=1 AND revision=?`, enabled, revision)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrRegistrationPolicyChanged
		}
		return nil
	})
	if err != nil {
		return RegistrationPolicy{}, err
	}
	return RegistrationPolicy{Public: enabled, Revision: revision + 1}, nil
}

// A nil clientIP selects the invitation-only entry point. An explicit code is
// always consumed as an invitation, including while public registration is open.
func (s *Service) admitRegistration(ctx context.Context, tx *sql.Tx, code string, clientIP *string, now time.Time) error {
	if code = strings.TrimSpace(code); code != "" {
		return consumeInvite(ctx, tx, code, now.Format("2006-01-02 15:04:05.000000"))
	}
	if clientIP == nil {
		return ErrInvalidInviteCode
	}
	var enabled bool
	var hour int64
	// Use the database clock so all replicas charge the same hourly window.
	policyQuery := `SELECT public_enabled, CAST(strftime('%s','now') AS INTEGER)/3600 FROM platform_registration_policy WHERE id=1`
	if s.dialect == database.DialectMySQL {
		policyQuery = s.locked(`SELECT public_enabled, UNIX_TIMESTAMP() DIV 3600 FROM platform_registration_policy WHERE id=1`)
	}
	if err := tx.QueryRowContext(ctx, policyQuery).Scan(&enabled, &hour); err != nil {
		return err
	}
	if !enabled {
		return ErrInvalidInviteCode
	}
	addr, err := netip.ParseAddr(*clientIP)
	if err != nil {
		return ErrSignupLimited
	}
	addr = addr.Unmap()
	network := addr.String()
	if addr.Is6() {
		network = netip.PrefixFrom(addr, 64).Masked().String()
	}
	// This row lock also orders policy changes against admission. Only successful
	// public signups create counters and each hour has at most the global limit.
	if _, err := tx.ExecContext(ctx, `DELETE FROM platform_registration_counts WHERE window_hour < ?`, hour-1); err != nil {
		return err
	}
	for _, bucket := range []struct {
		key   string
		limit int
	}{{"total", registrationsPerHour}, {sha256Hex(network), registrationsPerNetwork}} {
		var used int
		err := tx.QueryRowContext(ctx, s.locked(`SELECT used FROM platform_registration_counts WHERE window_hour=? AND subject_key=?`), hour, bucket.key).Scan(&used)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO platform_registration_counts(window_hour,subject_key,used) VALUES(?,?,1)`, hour, bucket.key)
		case err != nil:
			return err
		case used >= bucket.limit:
			return ErrSignupLimited
		default:
			_, err = tx.ExecContext(ctx, `UPDATE platform_registration_counts SET used=used+1 WHERE window_hour=? AND subject_key=?`, hour, bucket.key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
