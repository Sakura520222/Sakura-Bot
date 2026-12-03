// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestMySQLTenantErasureWaitsForPaymentRetirement(t *testing.T) {
	db := openLifecycleMySQL(t)
	db.SetMaxOpenConns(2)
	owner, retiring, _ := lifecycleTenant(t, db, "retiring-payments")
	_, other, _ := lifecycleTenant(t, db, "other-payments")
	ctx := t.Context()
	second, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	svc := New(database.NewPlatformDB(db), database.DialectMySQL, nil, "", nil, "")
	now := time.Now().UTC()
	svc.now = func() time.Time { return now }
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := second.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const order = `INSERT INTO payment_orders(id,tenant_id,provider,external_order_id,status)
		VALUES(?,?,'stripe',?,?)`
	exec(order, database.NewUUIDv7Hex(), other, "other-order", "pending")
	if err := svc.Schedule(owner, retiring); err != nil {
		t.Fatal(err)
	}

	var calls int
	var replaceLease bool
	var reconciliationErr error
	svc.UsePaymentRetirement(func(work context.Context, tid string) error {
		calls++
		if tc, ok := tenant.FromContext(work); !ok || tc.TenantID != retiring || tid != retiring {
			t.Fatalf("unexpected retirement scope %q: %+v", tid, tc)
		}
		bounded, cancel := context.WithTimeout(work, 3*time.Second)
		defer cancel()
		tx, err := second.BeginTx(bounded, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var status string
		if err = tx.QueryRowContext(bounded, `SELECT status FROM tenants WHERE id=? FOR UPDATE`, tid).Scan(&status); err != nil {
			return err
		}
		if status != "cooling" && status != "deleting" {
			t.Fatalf("payment retirement ran in %s", status)
		}
		if replaceLease {
			if _, err = tx.ExecContext(bounded, `UPDATE tenant_erasure_jobs SET lease_id=? WHERE tenant_id=?`, database.NewUUIDv7Hex(), tid); err != nil {
				return err
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		return reconciliationErr
	})
	if worked, err := svc.Step(ctx); worked || err != nil || calls != 0 {
		t.Fatalf("payment retirement ran before the cooling deadline: %v %v calls=%d", worked, err, calls)
	}
	now = now.Add(Cooling + time.Second)
	step := func(want error) {
		t.Helper()
		worked, err := svc.Step(ctx)
		if !worked || !errors.Is(err, want) {
			t.Fatalf("retirement step: worked=%v got=%v want=%v", worked, err, want)
		}
	}
	assertState := func(wantStatus, wantPhase, wantReason string) {
		t.Helper()
		var status, phase, reason string
		if err := second.QueryRowContext(ctx, `SELECT t.status,j.phase,j.reason_code FROM tenants t
			JOIN tenant_erasure_jobs j ON j.tenant_id=t.id WHERE t.id=?`, retiring).Scan(&status, &phase, &reason); err != nil {
			t.Fatal(err)
		}
		if status != wantStatus || phase != wantPhase || reason != wantReason {
			t.Fatalf("retirement state = %s/%s/%s, want %s/%s/%s", status, phase, reason, wantStatus, wantPhase, wantReason)
		}
	}
	replaceLease = true
	step(nil)
	assertState("cooling", "cooling", "")
	replaceLease = false
	exec(`UPDATE tenant_erasure_jobs SET lease_id='',due_at=? WHERE tenant_id=?`, now.Unix(), retiring)

	reconciliationErr = errors.New("fixture payment provider unavailable")
	step(errFinance)
	assertState("cooling", "cooling", "finance_review")
	reconciliationErr = nil
	now = now.Add(time.Minute)

	blockers := []struct{ table, insert string }{
		{"payment_orders", `INSERT INTO payment_orders(id,tenant_id,provider,external_order_id,status) VALUES(?,?,'stripe','pending-order','pending')`},
		{"payment_orders", `INSERT INTO payment_orders(id,tenant_id,provider,external_order_id,status) VALUES(?,?,'stripe','failed-order','failed')`},
		{"billing_stripe_checkouts", `INSERT INTO billing_stripe_checkouts(request_key,tenant_id,amount_micros,config_digest,first_attempt_ms,checkout_url)
			VALUES(?,?,10000,'fixture',0,'')`},
		{"billing_paddle_checkouts", `INSERT INTO billing_paddle_checkouts(request_key,tenant_id,claim,amount_micros,plan_code,months,monthly_grant_micros,grace_days,order_id,transaction_id,checkout_url,created_at)
			VALUES(?,?,'fixture',10000,'fixture',1,0,0,'','','',CURRENT_TIMESTAMP(6))`},
	}
	for _, blocker := range blockers {
		exec(blocker.insert, database.NewUUIDv7Hex(), retiring)
		step(errFinance)
		assertState("cooling", "cooling", "finance_review")
		exec("UPDATE "+ident(blocker.table)+" SET retirement_closed_at=? WHERE tenant_id=?", now.Unix(), retiring)
		now = now.Add(time.Minute)
	}
	step(nil)
	assertState("deleting", "sql", "")

	// A job resumed from an older binary can already be in the SQL phase.
	exec(order, database.NewUUIDv7Hex(), retiring, "previous-version-order", "pending")
	previous := calls
	step(errFinance)
	assertState("deleting", "sql", "finance_review")
	if calls != previous+1 {
		t.Fatal("skipped payment retirement during a resumed SQL erasure")
	}
	var pending int
	if err := second.QueryRowContext(ctx, `SELECT COUNT(*) FROM payment_orders
		WHERE tenant_id IN (?,?) AND status='pending' AND retirement_closed_at=0`, retiring, other).Scan(&pending); err != nil || pending != 2 {
		t.Fatalf("pending orders were removed before resolution: %d %v", pending, err)
	}
}
