// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"time"
)

// A bot-wide monotonically increasing turn prevents a tenant with old jobs
// from monopolizing claims. It remains ordered across replicas and clock ties.
func (r *Runtime) recordTurn(ctx context.Context, tid string) error {
	if tid == "" {
		return nil
	}
	tx, err := r.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	insert := `INSERT INTO telegram_dispatch_turns(account_id,bot_id,tenant_id,served_at) VALUES(?,?,?,?)`
	suffix := ""
	if r.dialect == database.DialectMySQL {
		insert += " ON DUPLICATE KEY UPDATE served_at=served_at"
		suffix = " FOR UPDATE"
	} else {
		insert += " ON CONFLICT(account_id,bot_id,tenant_id) DO NOTHING"
	}
	if _, err = tx.ExecContext(ctx, insert, r.account, r.botID, "", int64(0)); err != nil {
		return err
	}
	var last int64
	if err = tx.QueryRowContext(ctx, `SELECT served_at FROM telegram_dispatch_turns WHERE account_id=? AND bot_id=? AND tenant_id=''`+suffix, r.account, r.botID).Scan(&last); err != nil {
		return err
	}
	next := max(last+1, r.now().UnixMicro())
	if _, err = tx.ExecContext(ctx, insert, r.account, r.botID, tid, next); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE telegram_dispatch_turns SET served_at=? WHERE account_id=? AND bot_id=? AND tenant_id IN ('',?)`, next, r.account, r.botID, tid)
	if err != nil {
		return err
	}
	return tx.Commit()
}
func (r *Runtime) runAdditionalConsumer(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.wake:
		case <-timer.C:
		}
		worked, err := r.ProcessOne(ctx)
		delay := time.Second
		if err == nil && worked {
			delay = time.Millisecond
		}
		timer.Reset(delay)
	}
}
func (r *Runtime) RunAssistant(ctx context.Context) error {
	if r.qaWebhookKeys != nil {
		return ErrQATransport
	}
	return r.runConcurrentInbox(ctx)
}

func (r *Runtime) runConcurrentInbox(ctx context.Context) error {
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{}, 3)
	for range 3 {
		go func() { _ = r.runAdditionalConsumer(child); done <- struct{}{} }()
	}
	// Only the primary consumer registers the receiver and prunes the inbox.
	err := r.consumeInbox(child, true)
	cancel()
	for range 3 {
		<-done
	}
	return err
}
