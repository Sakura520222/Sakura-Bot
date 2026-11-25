// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package automation

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/scheduler"
)

func (s *Store) nextScheduled(ctx context.Context, tx *database.TenantTx, tid, expr string) (int64, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT timezone,id AS tenant_id FROM tenants WHERE id=?`, tid)
	if err != nil {
		return 0, err
	}
	var tz, id string
	if err := row.Scan(&tz, &id); err != nil {
		return 0, err
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return 0, ErrInvalid
	}
	cron, err := scheduler.ParseCron(expr)
	if err != nil {
		return 0, ErrInvalid
	}
	next := cron.Next(s.now().In(loc))
	if next.IsZero() {
		return 0, ErrInvalid
	}
	return next.UnixMilli(), nil
}

func (s *Store) configureSchedule(ctx context.Context, tx *database.TenantTx, tid, cid string, rule Rule) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM workflow_schedules WHERE tenant_id=? AND workflow_id=?`, tid, rule.ID); err != nil {
		return err
	}
	d := rule.Definition
	if !rule.Enabled || d.Trigger != "schedule" {
		return nil
	}
	next, err := s.nextScheduled(ctx, tx, tid, d.Cron)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO workflow_schedules (workflow_id,tenant_id,community_id,asset_id,cron_expr,next_at)
 SELECT ?,m.tenant_id,m.community_id,m.id,?,? FROM managed_chats m WHERE m.tenant_id=? AND m.community_id=? AND m.id=? AND m.enabled=TRUE`,
		rule.ID, d.Cron, next, tid, cid, d.Asset)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMissing
	}
	return nil
}

// A missed schedule produces one catch-up run. Queue insertion and moving the
// cron cursor share a transaction, so two replicas cannot fire the same tick.
func (s *Store) TickSchedule(ctx context.Context) (bool, error) {
	var tid, id string
	err := s.db.Raw().QueryRowContext(ctx, `SELECT tenant_id,workflow_id FROM workflow_schedules w WHERE next_at<=? AND EXISTS (SELECT 1 FROM tenants t WHERE t.id=w.tenant_id AND t.status='active') ORDER BY next_at,workflow_id LIMIT 1`, s.now().UnixMilli()).Scan(&tid, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	worked := false
	err = s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		row, err := tx.QueryRowContext(ctx, `SELECT community_id,asset_id,cron_expr,next_at FROM workflow_schedules WHERE tenant_id=? AND workflow_id=? AND next_at<=?`+s.lock(), tid, id, s.now().UnixMilli())
		if err != nil {
			return err
		}
		var cid, asset, expr string
		var due int64
		if err = row.Scan(&cid, &asset, &expr, &due); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		next, err := s.nextScheduled(ctx, tx, tid, expr)
		if err != nil {
			return err
		}
		_, err = s.publish(ctx, tx, tenant.ManagedChat{ID: asset, TenantID: tid, CommunityID: cid}, source{kind: "schedule", key: strconv.FormatInt(due, 10)}, id)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE workflow_schedules SET next_at=? WHERE tenant_id=? AND workflow_id=?`, next, tid, id)
		worked = err == nil
		return err
	})
	return worked, err
}
