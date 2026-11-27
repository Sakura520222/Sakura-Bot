// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

// AttachQAConsumer registers an initialized worker that can process the
// original QA dispatcher. The billing connection is its liveness witness.
func (r *Runtime) AttachQAConsumer(ctx context.Context, owner string, dispatch LegacyQADispatch) (func(), error) {
	if r.qaWebhookKeys == nil || dispatch == nil || len(owner) != 32 || r.qaConsumer != "" {
		return nil, ErrQATransport
	}
	tx, err := r.db.Raw().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := lockQATransport(ctx, tx, r.botID, "webhook"); err != nil {
		return nil, err
	}
	var oldRuntime, live bool
	err = tx.QueryRowContext(ctx, `SELECT IS_USED_LOCK(CONCAT('qa_runtime:',DATABASE())) IS NOT NULL,
		IS_USED_LOCK(CONCAT('qa38:',?)) IS NOT NULL`, owner).Scan(&oldRuntime, &live)
	if err != nil {
		return nil, err
	}
	if oldRuntime || !live {
		return nil, errors.New("cannot join the QA webhook while an older QA runtime owns the receiver or this worker is disconnected")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO telegram_qa_consumers(bot_id,owner_id) VALUES(?,?)`, r.botID, owner); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE telegram_qa_transports SET mode='webhook',updated_at=? WHERE bot_id=?`,
		r.now().UnixMilli(), r.botID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.qaConsumer, r.qaLegacy = owner, dispatch
	return func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		_, _ = r.db.Raw().ExecContext(cleanup, `DELETE FROM telegram_qa_consumers WHERE bot_id=? AND owner_id=?`, r.botID, owner)
	}, nil
}

func lockQATransport(ctx context.Context, tx *sql.Tx, botID int64, initial string) (string, error) {
	_, err := tx.ExecContext(ctx, `INSERT INTO telegram_qa_transports(bot_id,mode,updated_at) VALUES(?,?,?)
		ON DUPLICATE KEY UPDATE bot_id=bot_id`, botID, initial, time.Now().UnixMilli())
	if err != nil {
		return "", err
	}
	var mode string
	err = tx.QueryRowContext(ctx, `SELECT mode FROM telegram_qa_transports WHERE bot_id=? FOR UPDATE`, botID).Scan(&mode)
	return mode, err
}

func activeQAConsumer(ctx context.Context, query interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, botID int64) (bool, error) {
	var active bool
	err := query.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM telegram_qa_consumers
		WHERE bot_id=? AND IS_USED_LOCK(CONCAT('qa38:',owner_id)) IS NOT NULL)`, botID).Scan(&active)
	return active, err
}

// OriginalQAActive reads the same connection-bound evidence used to fence
// receiver changes. A configured Webhook or a leftover consumer row is not liveness.
func (r *Runtime) OriginalQAActive(ctx context.Context) (bool, error) {
	if r == nil || r.dialect != database.DialectMySQL || !r.pollingAssistant {
		return false, ErrQATransport
	}
	db := r.db.Raw()
	if r.qaWebhookKeys != nil {
		return activeQAConsumer(ctx, db, r.botID)
	}
	var active bool
	err := db.QueryRowContext(ctx, `SELECT IS_USED_LOCK(CONCAT('qa_runtime:',DATABASE())) IS NOT NULL
		AND EXISTS (SELECT 1 FROM telegram_qa_transports WHERE bot_id=? AND mode='polling')`, r.botID).Scan(&active)
	return active, err
}

// A live worker keeps a chat so successive updates can extend or cancel the
// same in-flight QA turn and accumulate an album. The inbox lease still
// serializes individual deliveries and fences interrupted Telegram sends.
// Idle affinity lasts longer than the maximum configured 30-minute QA job.
const qaChatIdle = time.Hour

const legacyQAWithAffinity = ` AND i.kind='qa_legacy'
	AND EXISTS(SELECT 1 FROM telegram_qa_transports t WHERE t.bot_id=i.bot_id AND t.mode='webhook')
	AND NOT EXISTS(SELECT 1 FROM telegram_qa_partition_owners o WHERE o.bot_id=i.bot_id AND o.partition_key=i.partition_key
		AND o.owner_id<>? AND o.last_used_ms>? AND IS_USED_LOCK(CONCAT('qa38:',o.owner_id)) IS NOT NULL)`

func (r *Runtime) claimQAChat(ctx context.Context, partition string) (bool, error) {
	now := r.now()
	tx, err := r.db.Raw().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO telegram_qa_partition_owners(bot_id,partition_key,owner_id,last_used_ms)
		SELECT bot_id,?,?,? FROM telegram_qa_transports WHERE bot_id=? AND mode='webhook'
			AND IS_USED_LOCK(CONCAT('qa38:',?)) IS NOT NULL
		ON DUPLICATE KEY UPDATE owner_id=IF(telegram_qa_partition_owners.last_used_ms<=?
			OR IS_USED_LOCK(CONCAT('qa38:',telegram_qa_partition_owners.owner_id)) IS NULL,
			?,telegram_qa_partition_owners.owner_id)`, partition, r.qaConsumer, now.UnixMilli(),
		r.botID, r.qaConsumer, now.Add(-qaChatIdle).UnixMilli(), r.qaConsumer)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE telegram_qa_partition_owners o
		JOIN telegram_qa_transports t ON t.bot_id=o.bot_id AND t.mode='webhook'
		SET o.last_used_ms=GREATEST(o.last_used_ms+1,?)
		WHERE o.bot_id=? AND o.partition_key=? AND o.owner_id=? AND IS_USED_LOCK(CONCAT('qa38:',o.owner_id)) IS NOT NULL`,
		now.UnixMilli(), r.botID, partition, r.qaConsumer)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Runtime) pruneQAConsumers(ctx context.Context) error {
	if _, err := r.db.Raw().ExecContext(ctx, `DELETE FROM telegram_qa_consumers
		WHERE bot_id=? AND IS_USED_LOCK(CONCAT('qa38:',owner_id)) IS NULL LIMIT 1000`, r.botID); err != nil {
		return err
	}
	_, err := r.db.Raw().ExecContext(ctx, `DELETE FROM telegram_qa_partition_owners
		WHERE bot_id=? AND (last_used_ms<=? OR IS_USED_LOCK(CONCAT('qa38:',owner_id)) IS NULL) LIMIT 1000`,
		r.botID, r.now().Add(-qaChatIdle).UnixMilli())
	return err
}
