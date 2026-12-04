package originalwebhook

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

const (
	nativeHeartbeat   = 5 * time.Second
	nativeFreshness   = 30 * time.Second
	telegramRetention = 24 * time.Hour
)

type RemoteReceiver struct {
	URL     string `json:"url"`
	Pending int64  `json:"pending_update_count"`
}

var ErrNativeInactive = errors.New("original MTProto receiver is no longer active")

// ErrWebhookInactive means the original receiver has not activated Webhook mode.
var ErrWebhookInactive = errors.New("original Webhook cutover is not active")

var ErrHostedInboxNotDrained = errors.New("outgoing main Bot hosted inbox is not drained")

// RequireMainInboxTransport shares the cutover fence until the hosted inbox
// write commits. A competing cutover must finish before this producer can retry.
func RequireMainInboxTransport(ctx context.Context, tx *sql.Tx, bot int64, expected string) error {
	var mode string
	err := tx.QueryRowContext(ctx, "SELECT mode FROM main_bot_transport WHERE bot_id=?"+tryShareLock, bot).Scan(&mode)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if mode == expected {
		return nil
	}
	if expected == "mtproto" {
		return ErrNativeInactive
	}
	return ErrWebhookInactive
}

// The caller holds the transport row exclusively, so an outgoing producer
// cannot create new hosted work between this check and the mode change.
func (q *Queue) requireHostedInboxDrained(ctx context.Context, tx *sql.Tx, outgoingAccount string) error {
	var pending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM telegram_webhook_inbox
		WHERE account_id=? AND bot_id=? AND status IN ('pending','working','sending'))`, outgoingAccount, q.bot).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return fmt.Errorf("%w: keep %s active until pending, working and sending deliveries finish", ErrHostedInboxNotDrained, outgoingAccount)
	}
	return nil
}

// RecordNative persists the protocol-independent facts before the original
// dispatcher may act. No message, callback payload or access hash is stored.
func (q *Queue) RecordNative(ctx context.Context, event mtproto.WebhookEvent) (bool, error) {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var mode string
	err = tx.QueryRowContext(ctx, "SELECT mode FROM main_bot_transport WHERE bot_id=? FOR SHARE", q.bot).Scan(&mode)
	if err != nil {
		return false, err
	}
	if mode != "mtproto" {
		return false, ErrNativeInactive
	}
	pin, allowed, err := q.scope(ctx, tx, event, true, shareLock)
	if err != nil {
		return false, err
	}
	if !allowed {
		return true, nil
	} // Not a delivery handled by the original Webhook queue.
	if foreign, err := foreignForward(ctx, tx, event, shareLock); err != nil || foreign {
		return true, err
	}
	if event.Kind == "participants" {
		delivery := event.ServiceID
		if delivery == 0 {
			return true, nil
		}
		allowed, err = q.members(ctx, tx, pin, delivery, &event)
	} else {
		allowed, err = q.checkpoint(ctx, tx, pin, 0, event)
	}
	if err != nil {
		return false, err
	}
	return allowed, tx.Commit()
}

// TrackNative runs for the process which owns the MTProto session. An
// interruption or an unrecorded delivery restarts the observation window.
func (q *Queue) TrackNative(ctx context.Context, healthy func() bool, invalidated func() bool) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	reset := true
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		if healthy() {
			reset = invalidated() || reset
			now := time.Now().UnixMilli()
			_, err := q.db.ExecContext(ctx, `UPDATE main_bot_transport
    SET observed_since_ms=IF(? OR heartbeat_ms<? OR observed_since_ms=0,?,observed_since_ms),heartbeat_ms=?
    WHERE bot_id=? AND mode='mtproto'`, reset, now-nativeFreshness.Milliseconds(), now, now, q.bot)
			reset = err != nil
		} else {
			reset = true
		}
		timer.Reset(nativeHeartbeat)
	}
}

// ActivateWebhook changes only the database fence. The actual registration
// uses Register under the same lock. The old binary cannot prove which items
// in Telegram's existing backlog were delivered through MTProto.
func (q *Queue) ActivateWebhook(ctx context.Context, endpoint string, remote func(context.Context) (RemoteReceiver, error)) error {
	if endpoint == "" {
		return errors.New("original main Webhook requires a configured HTTPS endpoint")
	}
	tx, err := q.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO main_bot_transport(bot_id,mode,changed_ms) VALUES(?,'mtproto',?) ON DUPLICATE KEY UPDATE bot_id=bot_id`, q.bot, time.Now().UnixMilli()); err != nil {
		return err
	}
	o, err := loadObservation(ctx, tx, q.bot)
	if err != nil {
		return err
	}
	if o.mode != "mtproto" && o.mode != "webhook" {
		return errors.New("main Bot transport fence has an invalid mode")
	}
	state, err := remote(ctx)
	if err != nil {
		return err
	}
	if state.URL != "" && (state.URL != endpoint || o.mode != "webhook") {
		return errors.New("main Bot already has a different receiver")
	}
	if o.mode == "mtproto" {
		if err := q.requireHostedInboxDrained(ctx, tx, "main-native"); err != nil {
			return err
		}
	}
	if o.mode == "mtproto" && state.Pending > 0 {
		now := time.Now().UnixMilli()
		if !o.coveredBacklog(now) {
			prepared, err := q.matchesHandover(ctx, tx, o, endpoint, now)
			if err != nil {
				return err
			}
			if !prepared {
				return fmt.Errorf("main Bot has %d pending updates and no valid cutover observation", state.Pending)
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE main_bot_transport SET mode='webhook',changed_ms=? WHERE bot_id=?`, time.Now().UnixMilli(), q.bot); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM main_bot_webhook_handover WHERE bot_id=?`, q.bot); err != nil {
		return err
	}
	return tx.Commit()
}
