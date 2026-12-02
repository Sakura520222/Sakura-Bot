// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
)

type sendBucket struct {
	key         string
	rate, burst float64
	next        int64
}

// A virtual next-send time encodes each token bucket. Serialize account,
// tenant and destination rows in this order across all control-plane replicas.
func (r *Runtime) reserveSend(ctx context.Context, tenantID string, chatID int64, priority ratelimit.Priority, units int) (time.Duration, error) {
	cfg := ratelimit.DefaultConfig()
	buckets := []sendBucket{
		{"account", cfg.GlobalRatePerSec, cfg.GlobalBurst, 0},
	}
	if priority >= ratelimit.PriorityAI {
		share := 1 - cfg.SafetyReserveRatio
		buckets = append(buckets, sendBucket{"nonurgent", cfg.GlobalRatePerSec * share, math.Floor(cfg.GlobalBurst * share), 0})
	}
	if priority == ratelimit.PriorityBackground {
		buckets = append(buckets, sendBucket{"background", cfg.GlobalRatePerSec * .5, math.Floor(cfg.GlobalBurst * .5), 0})
	}
	tenantBurst, chatBurst := cfg.TenantBurst, cfg.ChatBurst
	if priority >= ratelimit.PriorityAI {
		tenantBurst = max(1, tenantBurst-1)
		chatBurst = max(1, chatBurst-1)
	}
	buckets = append(buckets, sendBucket{"tenant:" + tenantID, cfg.GlobalRatePerSec * cfg.TenantFairShareRatio, tenantBurst, 0})
	if chatID != 0 {
		buckets = append(buckets, sendBucket{"chat:" + strconv.FormatInt(chatID, 10), cfg.ChatRatePerMin / 60, chatBurst, 0})
	}
	units = max(1, min(10, units))
	if r.redisClient != nil {
		return r.redisReserve(ctx, tenantID, buckets, units)
	}
	tx, err := r.db.Raw().BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if tenantID != "" {
		active, err := r.lockActiveInboxTenant(ctx, tx, tenantID, false)
		if err != nil {
			return 0, err
		}
		if !active {
			return 0, sharedcache.ErrTenantRoutingCleared
		}
	}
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
		allowed := max(cooldown, next-(int64(b.burst)-min(int64(units), int64(b.burst)))*step)
		if now < allowed {
			return time.Duration(allowed-now) * time.Millisecond, nil
		}
		buckets[i].next = max(now, next) + int64(units)*step
	}
	for _, b := range buckets {
		if _, err = tx.ExecContext(ctx, `UPDATE telegram_webhook_send_limits SET next_ms=? WHERE account_id=? AND bot_id=? AND bucket_key=?`, b.next, r.account, r.botID, b.key); err != nil {
			return 0, err
		}
	}
	return 0, tx.Commit()
}

func (r *Runtime) floodWait(ctx context.Context, chatID int64, d time.Duration) error {
	until := r.now().Add(d).UnixMilli()
	key := "account"
	if chatID != 0 {
		key = "chat:" + strconv.FormatInt(chatID, 10)
	}
	if r.redisClient != nil {
		return r.redisCooldown(ctx, key, d)
	}
	tx, err := r.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if r.customOwner != "" {
		active, err := r.lockActiveInboxTenant(ctx, tx, r.customOwner, false)
		if err != nil || !active {
			return err
		}
	}
	keys := []string{key}
	if chatID != 0 {
		q := `INSERT INTO telegram_webhook_send_limits(account_id,bot_id,bucket_key,next_ms,cooldown_until) VALUES(?,?,'flood-observation',0,0)`
		suffix := ""
		if r.dialect == database.DialectMySQL {
			q += " ON DUPLICATE KEY UPDATE next_ms=next_ms"
			suffix = " FOR UPDATE"
		} else {
			q += " ON CONFLICT(account_id,bot_id,bucket_key) DO NOTHING"
		}
		if _, err = tx.ExecContext(ctx, q, r.account, r.botID); err != nil {
			return err
		}
		var previous, ends int64
		if err = tx.QueryRowContext(ctx, `SELECT next_ms,cooldown_until FROM telegram_webhook_send_limits WHERE account_id=? AND bot_id=? AND bucket_key='flood-observation'`+suffix, r.account, r.botID).Scan(&previous, &ends); err != nil {
			return err
		}
		if previous != 0 && previous != chatID && ends > r.now().UnixMilli() {
			keys = []string{"account", key}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE telegram_webhook_send_limits SET next_ms=?,cooldown_until=? WHERE account_id=? AND bot_id=? AND bucket_key='flood-observation'`, chatID, r.now().Add(5*time.Second).UnixMilli(), r.account, r.botID); err != nil {
			return err
		}
	}
	for _, k := range keys {
		if _, err = tx.ExecContext(ctx, `UPDATE telegram_webhook_send_limits SET cooldown_until=?
        WHERE account_id=? AND bot_id=? AND bucket_key=? AND cooldown_until<?`, until, r.account, r.botID, k, until); err != nil {
			return err
		}
	}
	return tx.Commit()
}
