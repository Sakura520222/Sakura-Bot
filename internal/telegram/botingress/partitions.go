// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"time"
)

func (r *Runtime) acquirePartition(ctx context.Context, e entry, now int64) (bool, error) {
	q := `INSERT INTO telegram_webhook_partitions (account_id,bot_id,partition_key) VALUES (?,?,?)`
	if r.dialect == database.DialectMySQL {
		q += " ON DUPLICATE KEY UPDATE partition_key=partition_key"
	} else {
		q += " ON CONFLICT(account_id,bot_id,partition_key) DO NOTHING"
	}
	if _, err := r.db.Raw().ExecContext(ctx, q, r.account, r.botID, e.partition); err != nil {
		return false, err
	}
	result, err := r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_partitions SET lease_id=?,lease_until=? WHERE account_id=? AND bot_id=? AND partition_key=? AND lease_until<=?`, e.lease, now+60000, r.account, r.botID, e.partition, now)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Runtime) releasePartition(ctx context.Context, e entry) {
	// If the DB is unavailable, the bounded lease enables automatic recovery.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, _ = r.db.Raw().ExecContext(cleanup, `DELETE FROM telegram_webhook_partitions WHERE account_id=? AND bot_id=? AND partition_key=? AND lease_id=?`, r.account, r.botID, e.partition, e.lease)
}
