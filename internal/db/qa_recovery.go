package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Each runtime has a distinct connection-bound liveness witness. It is never
// a shared admission lock. A disconnected or crashed process releases it.
func (m *Manager) HoldQABillingRuntime(ctx context.Context, stop context.CancelFunc) (func(), error) {
	return m.holdQARuntime(ctx, stop, false)
}

// QABillingRuntimeID identifies this process's live MySQL witness.
func (m *Manager) QABillingRuntimeID() string {
	if id := m.qaOwner.Load(); id != nil {
		return *id
	}
	return ""
}
func (m *Manager) holdQARuntime(ctx context.Context, stop context.CancelFunc, exclusive bool) (func(), error) {
	// Keep liveness independent of the application's bounded transaction pool.
	source := m.DB
	closeSource := func() {}
	if m.qaConnector != nil {
		dedicated := sql.OpenDB(m.qaConnector)
		dedicated.SetMaxOpenConns(1)
		source = dedicated
		closeSource = func() { _ = dedicated.Close() }
	}
	conn, e := source.Conn(ctx)
	if e != nil {
		closeSource()
		return nil, e
	}
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }); _ = conn.Close(); closeSource() }
	var acquired int
	if exclusive {
		if e = conn.QueryRowContext(ctx, "SELECT GET_LOCK(CONCAT('qa_runtime:',DATABASE()),0)").Scan(&acquired); e != nil || acquired != 1 {
			discard()
			return nil, errors.New("another assistant runtime holds the database lease")
		}
	}
	id := database.NewUUIDv7Hex()
	name := "qa38:" + id
	if e = conn.QueryRowContext(ctx, "SELECT GET_LOCK(?,0)", name).Scan(&acquired); e != nil || acquired != 1 {
		discard()
		return nil, fmt.Errorf("could not acquire QA runtime witness: %v", e)
	}
	if !m.qaOwner.CompareAndSwap(nil, &id) {
		discard()
		return nil, errors.New("QA runtime already attached")
	}
	work, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTicker(3 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-timer.C:
			}
			check, finish := context.WithTimeout(work, 2*time.Second)
			var same bool
			e := conn.QueryRowContext(check, "SELECT IS_USED_LOCK(?)=CONNECTION_ID()", name).Scan(&same)
			finish()
			if e != nil || !same {
				stop()
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
		// Wait for the server to release the witness on orderly shutdown. A
		// TCP close alone can reach MySQL after the next recovery scan starts.
		release, finish := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		query := "DO RELEASE_LOCK(?)"
		if exclusive {
			query += ",RELEASE_LOCK(CONCAT('qa_runtime:',DATABASE()))"
		}
		_, _ = conn.ExecContext(release, query, name)
		finish()
		m.qaOwner.CompareAndSwap(&id, nil)
		discard()
	}, nil
}

// RecoverReservations handles unowned legacy rows after the old QA poller
// has stopped. Active reservations with runtime witnesses are skipped.
func (m *Manager) RecoverReservations(ctx context.Context) error {
	s, e := qaScopeFrom(ctx)
	if e != nil {
		return e
	}
	for {
		rows, e := m.DB.QueryContext(ctx, "SELECT r.id FROM "+s.table(qaReservations)+` r LEFT JOIN qa_tenant_reservation_owners o ON o.tenant_id=r.tenant_id AND o.community_id=r.community_id AND o.id=CONVERT(r.id USING utf8mb4) COLLATE utf8mb4_bin
  WHERE r.tenant_id=? AND r.community_id=? AND r.state='reserved' AND (o.owner_id IS NULL OR IS_USED_LOCK(CONCAT('qa38:',o.owner_id)) IS NULL) ORDER BY r.id LIMIT 64`, s.tid, s.cid)
		if e != nil {
			return e
		}
		var ids []string
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				rows.Close()
				return e
			}
			ids = append(ids, id)
		}
		e = errors.Join(rows.Err(), rows.Close())
		if e != nil || len(ids) == 0 {
			return e
		}
		if e = m.finishQA(ctx, ids, false, true, false); e != nil {
			return e
		}
	}
}
func (m *Manager) RecoverAbandonedQA(ctx context.Context) (int, error) {
	// Platform worker discovers ownership metadata only. Settlement runs with
	// the recovered scope, takes the message lock and checks liveness again.
	rows, e := m.DB.QueryContext(ctx, `SELECT o.tenant_id,o.community_id,o.id FROM qa_tenant_reservation_owners o WHERE IS_USED_LOCK(CONCAT('qa38:',o.owner_id)) IS NULL ORDER BY o.tenant_id,o.community_id,o.id LIMIT 64`)
	if e != nil {
		return 0, e
	}
	type item struct{ tid, cid, id string }
	var batch []item
	for rows.Next() {
		var v item
		if e = rows.Scan(&v.tid, &v.cid, &v.id); e != nil {
			rows.Close()
			return 0, e
		}
		batch = append(batch, v)
	}
	if e = errors.Join(rows.Err(), rows.Close()); e != nil {
		return 0, e
	}
	for i, v := range batch {
		scope := tenant.WithContext(ctx, tenant.Context{TenantID: v.tid, CommunityID: v.cid})
		if e = m.finishQA(scope, []string{v.id}, false, true, true); e != nil {
			return i, e
		}
	}
	return len(batch), nil
}
func (m *Manager) RunQAMaintenance(ctx context.Context, log *slog.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	backfilled := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		n, e := m.RecoverAbandonedQA(ctx)
		if e != nil && ctx.Err() == nil {
			log.Warn("QA 预约恢复稍后重试", "error", e)
		}
		if !backfilled {
			done, copyErr := m.BackfillQABatch(ctx)
			if copyErr == nil {
				backfilled = done
			} else if ctx.Err() == nil {
				log.Warn("QA 历史账务回填稍后重试", "error", copyErr)
				e = copyErr
			}
		}
		delay := 15 * time.Second
		if e == nil && (n > 0 || !backfilled) {
			delay = 250 * time.Millisecond
		}
		timer.Reset(delay)
	}
}
