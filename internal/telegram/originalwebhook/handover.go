// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package originalwebhook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const webhookHandoverTTL = 5 * time.Minute

type nativeObservation struct {
	mode                    string
	generation, since, last int64
}

func loadObservation(ctx context.Context, tx *sql.Tx, bot int64) (nativeObservation, error) {
	var o nativeObservation
	err := tx.QueryRowContext(ctx, `SELECT mode,changed_ms,observed_since_ms,heartbeat_ms
		FROM main_bot_transport WHERE bot_id=? FOR UPDATE`, bot).Scan(&o.mode, &o.generation, &o.since, &o.last)
	if errors.Is(err, sql.ErrNoRows) {
		return o, errors.New("main Bot transport fence is missing")
	}
	return o, err
}

func (o nativeObservation) live(now int64) bool {
	return o.since > 0 && o.last >= o.since && o.last <= now && now-o.last <= nativeFreshness.Milliseconds()
}

func (o nativeObservation) coveredBacklog(now int64) bool {
	return o.live(now) && o.last-o.since >= telegramRetention.Milliseconds()
}

const (
	upstreamWebhookActive      = "upstream_webhook_active"
	nativeReceiverInactive     = "native_receiver_inactive"
	nativeObservationStale     = "native_observation_stale"
	backlogRequiresObservation = "backlog_requires_observation"
)

func handoverBlockReason(o nativeObservation, state RemoteReceiver, now int64) string {
	switch {
	case state.URL != "":
		return upstreamWebhookActive
	case o.mode != "mtproto":
		return nativeReceiverInactive
	case !o.live(now):
		return nativeObservationStale
	case state.Pending > 0 && !o.coveredBacklog(now):
		return backlogRequiresObservation
	default:
		return ""
	}
}

// PrepareWebhook records the live cutover check before the original runtime
// stops. Native reception continues until the replacement takes the fence.
func (q *Queue) PrepareWebhook(ctx context.Context, endpoint string, remote func(context.Context) (RemoteReceiver, error)) error {
	if endpoint == "" {
		return errors.New("original main Webhook requires a configured HTTPS endpoint")
	}
	// Native deliveries also lock the transport row. Keep the Telegram
	// round trip outside the transaction so they can still record receipts.
	state, err := remote(ctx)
	if err != nil {
		return err
	}
	if state.URL != "" {
		return errors.New("main Bot already has a Webhook receiver")
	}
	tx, err := q.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, err := loadObservation(ctx, tx, q.bot)
	if err != nil {
		return err
	}
	now := time.Now()
	switch handoverBlockReason(o, state, now.UnixMilli()) {
	case nativeReceiverInactive:
		return errors.New("main Bot is not using the original MTProto receiver")
	case nativeObservationStale:
		return errors.New("main Bot's MTProto receive observation is not current")
	case backlogRequiresObservation:
		return fmt.Errorf("main Bot has %d pending updates and lacks 24 hours of continuous native receipts", state.Pending)
	}
	if err := q.requireHostedInboxDrained(ctx, tx, "main-native"); err != nil {
		return err
	}
	hash := sha256.Sum256([]byte(endpoint))
	if _, err := tx.ExecContext(ctx, `INSERT INTO main_bot_webhook_handover
		(bot_id,endpoint_sha256,native_generation_ms,observed_since_ms,heartbeat_ms,expires_ms) VALUES(?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE endpoint_sha256=VALUES(endpoint_sha256),native_generation_ms=VALUES(native_generation_ms),
			observed_since_ms=VALUES(observed_since_ms),heartbeat_ms=VALUES(heartbeat_ms),expires_ms=VALUES(expires_ms)`,
		q.bot, hash[:], o.generation, o.since, o.last, now.Add(webhookHandoverTTL).UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func (q *Queue) matchesHandover(ctx context.Context, tx *sql.Tx, o nativeObservation, endpoint string, now int64) (bool, error) {
	var hash []byte
	var generation, since, heartbeat, expires int64
	err := tx.QueryRowContext(ctx, `SELECT endpoint_sha256,native_generation_ms,observed_since_ms,heartbeat_ms,expires_ms
		FROM main_bot_webhook_handover WHERE bot_id=?`, q.bot).Scan(&hash, &generation, &since, &heartbeat, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	expected := sha256.Sum256([]byte(endpoint))
	// A preparation made with no backlog may only prove a short observation.
	// Once Telegram reports a backlog, its saved coverage must span retention.
	return bytes.Equal(hash, expected[:]) && generation == o.generation && since == o.since &&
		since > 0 && heartbeat >= since && heartbeat-since >= telegramRetention.Milliseconds() &&
		heartbeat <= o.last && o.last <= now && now <= expires, nil
}
