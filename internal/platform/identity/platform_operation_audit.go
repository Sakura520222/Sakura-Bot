// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
)

type platformOperationAuditKey struct{}

var ErrPlatformOperationAudit = errors.New("platform operation audit unavailable")

// WithPlatformOperationAudit asks the operation to commit its audit event
// with the mutation. Callers supply the actor after authorizing the request.
func WithPlatformOperationAudit(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, platformOperationAuditKey{}, actor)
}

type operationExec func(context.Context, string, ...any) (sql.Result, error)

func (s *Service) withPlatformOperationAudit(ctx context.Context, action string, apply func(operationExec) error) error {
	raw := s.platform.Raw()
	actor, audited := ctx.Value(platformOperationAuditKey{}).(string)
	if !audited {
		return apply(raw.ExecContext)
	}

	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := apply(tx.ExecContext); err != nil {
		return err
	}
	if err := audit.AppendPlatformTx(ctx, tx, audit.Entry{Action: action, Actor: actor, Success: true}); err != nil {
		return fmt.Errorf("%w: %w", ErrPlatformOperationAudit, err)
	}
	return tx.Commit()
}
