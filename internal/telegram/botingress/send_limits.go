// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"database/sql"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"math"
	"strconv"
	"time"
)

// A virtual next-send time encodes each token bucket. Serialize account,
// tenant and destination rows in this order across all control-plane replicas.
func (r *Runtime) reserveSend(ctx context.Context, tenantID string, chatID int64) (time.Duration, error) {
	cfg := ratelimit.DefaultConfig()
	buckets := []struct {
		key         string
		rate, burst float64
		next        int64
	}{
		{"account", cfg.GlobalRatePerSec, cfg.GlobalBurst, 0},
		{"tenant:" + tenantID, cfg.GlobalRatePerSec * cfg.TenantFairShareRatio, cfg.TenantBurst, 0},
		{"chat:" + strconv.FormatInt(chatID, 10), cfg.ChatRatePerMin / 60, cfg.ChatBurst, 0},
	}
	tx, err := r.db.Raw().BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	insert := `INSERT INTO telegram_webhook_send_limits (account_id,bot_id,bucket_key) VALUES (?,?,?)`
	read := `SELECT next_ms,cooldown_until FROM telegram_webhook_send_limits WHERE account_id=? AND bot_id=? AND bucket_key=?`
	if r.dialect == database.DialectMySQL {
		insert += " ON DUPLICATE KEY UPDATE next_ms=next_ms"
		read += " FOR UPDATE"
	} else {
		insert += " ON CONFLICT(account_id,bot_id,bucket_key) DO NOTHING"
	}
	now := r.now().UnixMilli()
	for i, b := range buckets {
		if _, err = tx.ExecContext(ctx, insert, r.account, r.botID, b.key); err != nil {
			return 0, err
		}
		var next, cooldown int64
		if err = tx.QueryRowContext(ctx, read, r.account, r.botID, b.key).Scan(&next, &cooldown); err != nil {
			return 0, err
		}
		step := int64(math.Ceil(1000 / b.rate))
		allowed := max(cooldown, next-(int64(b.burst)-1)*step)
		if now < allowed {
			return time.Duration(allowed-now) * time.Millisecond, nil
		}
		buckets[i].next = max(now, next) + step
	}
	for _, b := range buckets {
		if _, err = tx.ExecContext(ctx, `UPDATE telegram_webhook_send_limits SET next_ms=? WHERE account_id=? AND bot_id=? AND bucket_key=?`, b.next, r.account, r.botID, b.key); err != nil {
			return 0, err
		}
	}
	return 0, tx.Commit()
}

func (r *Runtime) floodWait(ctx context.Context, d time.Duration) error {
	until := r.now().Add(d).UnixMilli()
	_, err := r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_send_limits SET cooldown_until=?
        WHERE account_id=? AND bot_id=? AND bucket_key='account' AND cooldown_until<?`, until, r.account, r.botID, until)
	return err
}
