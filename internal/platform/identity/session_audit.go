// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var ErrSessionAudit = errors.New("cannot append session audit event")

type sessionAuditKey struct{}

// WithSessionAudit requires the caller's session mutation and the indicated
// audit event to commit together. The action is supplied by the server.
func WithSessionAudit(ctx context.Context, action string) context.Context {
	return context.WithValue(ctx, sessionAuditKey{}, strings.TrimSpace(action))
}

func sessionAuditAction(ctx context.Context) string {
	action, _ := ctx.Value(sessionAuditKey{}).(string)
	return action
}

func appendSessionAudit(ctx context.Context, tx *sql.Tx, tenantID, userID, action, target string) error {
	entry := audit.Entry{Action: action, Actor: userID, Target: target, Success: true}
	var err error
	if tenantID == "" {
		err = audit.AppendPlatformTx(ctx, tx, entry)
	} else {
		ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tenantID, ActorID: userID})
		err = audit.AppendTenantTx(ctx, tx, entry)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSessionAudit, err)
	}
	return nil
}

func auditIssuedSession(ctx context.Context, tx *sql.Tx, principal Principal, sessionID string) error {
	action := sessionAuditAction(ctx)
	if action == "" {
		return nil
	}
	tenantID := principal.TenantID
	if principal.IsPlatformOwner {
		tenantID = ""
	}
	return appendSessionAudit(ctx, tx, tenantID, principal.UserID, action, sessionID)
}

// revokeAuditedSessions locks only matching session rows. A refresh or switch
// may already hold the tenant and user rows when it needs its session to rotate.
func (s *Service) revokeAuditedSessions(ctx context.Context, action, predicate string, args ...any) error {
	tx, err := s.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	query := `SELECT s.id, s.tenant_id, s.user_id,
		COALESCE((SELECT u.is_platform_owner FROM platform_users u WHERE u.id=s.user_id),FALSE)
		FROM auth_sessions s WHERE s.revoked_at IS NULL AND ` + predicate + ` ORDER BY s.id`
	if s.dialect == database.DialectMySQL {
		query += " FOR UPDATE OF s"
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type session struct {
		id, tenantID, userID string
		platform             bool
	}
	var sessions []session
	for rows.Next() {
		var current session
		if err := rows.Scan(&current.id, &current.tenantID, &current.userID, &current.platform); err != nil {
			return err
		}
		sessions = append(sessions, current)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(sessions) == 0 {
		return nil
	}

	type auditScope struct{ tenantID, userID string }
	recorded := make(map[auditScope]bool)
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
	for _, session := range sessions {
		result, err := tx.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, now, session.id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		scope := auditScope{tenantID: session.tenantID, userID: session.userID}
		if session.platform {
			scope.tenantID = ""
		}
		if !recorded[scope] {
			if err := appendSessionAudit(ctx, tx, scope.tenantID, scope.userID, action, ""); err != nil {
				return err
			}
			recorded[scope] = true
		}
	}
	return tx.Commit()
}
