// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func (r *Runtime) acquirePartition(ctx context.Context, e entry, now int64) (bool, error) {
	exec := r.db.Raw().ExecContext
	var tx *sql.Tx
	if e.tenant != "" && (strings.HasPrefix(e.partition, "asset:") || strings.HasPrefix(e.partition, "ai:")) {
		var err error
		tx, err = r.db.Raw().BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		active, err := r.lockActiveInboxTenant(ctx, tx, e.tenant, false)
		if err != nil || !active {
			return false, err
		}
		exec = tx.ExecContext
	}
	q := `INSERT INTO telegram_webhook_partitions (account_id,bot_id,partition_key) VALUES (?,?,?)`
	if r.dialect == database.DialectMySQL {
		q += " ON DUPLICATE KEY UPDATE partition_key=partition_key"
	} else {
		q += " ON CONFLICT(account_id,bot_id,partition_key) DO NOTHING"
	}
	if _, err := exec(ctx, q, r.account, r.botID, e.partition); err != nil {
		return false, err
	}
	result, err := exec(ctx, `UPDATE telegram_webhook_partitions SET lease_id=?,lease_until=? WHERE account_id=? AND bot_id=? AND partition_key=? AND lease_until<=?`, e.lease, now+60000, r.account, r.botID, e.partition, now)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if tx != nil {
		return true, tx.Commit()
	}
	return true, nil
}

func (r *Runtime) releasePartition(ctx context.Context, e entry) {
	// If the DB is unavailable, the bounded lease enables automatic recovery.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, _ = r.db.Raw().ExecContext(cleanup, `DELETE FROM telegram_webhook_partitions WHERE account_id=? AND bot_id=? AND partition_key=? AND lease_id=?`, r.account, r.botID, e.partition, e.lease)
}
