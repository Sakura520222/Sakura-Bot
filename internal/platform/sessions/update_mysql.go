// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// UpdateMySQL atomically applies a change to one shared session. The callback
// receives nil for a new session and returns nil payload to remove the session.
// A missing session is left untouched when create is false.
func (s *Store) UpdateMySQL(ctx context.Context, kind string, actorID int64, stateKey string, create bool,
	change func(json.RawMessage) (json.RawMessage, time.Time, error)) error {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if s.scoped == nil || s.dialect != database.DialectMySQL {
		return errors.New("更新共享会话需要 MySQL")
	}
	tx, err := s.scoped.BeginTenantTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	const timeFormat = "2006-01-02 15:04:05.000000"
	if create {
		_, err = tx.ExecContext(ctx, `INSERT INTO interactive_sessions(id,tenant_id,session_kind,actor_id,state_key,payload,expires_at)
  VALUES(?,?,?,?,?,'null',?) ON DUPLICATE KEY UPDATE id=id`,
			database.NewUUIDv7Hex(), tenantID, kind, actorID, stateKey, s.nowFn().UTC().Format(timeFormat))
		if err != nil {
			return err
		}
	}
	row, err := tx.QueryRowContext(ctx, `SELECT id,CAST(payload AS CHAR) FROM interactive_sessions
  WHERE tenant_id=? AND session_kind=? AND actor_id=? AND state_key=? FOR UPDATE`, tenantID, kind, actorID, stateKey)
	if err != nil {
		return err
	}
	var id, raw string
	if err := row.Scan(&id, &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) && !create {
			return nil
		}
		return err
	}
	var current json.RawMessage
	if raw != "null" {
		current = json.RawMessage(raw)
	}
	payload, expiresAt, err := change(current)
	if err != nil {
		return err
	}
	if payload == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM interactive_sessions WHERE tenant_id=? AND id=?`, tenantID, id)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE interactive_sessions SET payload=?,expires_at=? WHERE tenant_id=? AND id=?`,
			string(payload), expiresAt.UTC().Format(timeFormat), tenantID, id)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
