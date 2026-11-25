// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestPrepaidPlanTerms(t *testing.T) {
	db, svc := openBillingTestDB(t)
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: regressTenant})
	for _, ddl := range []string{
		`CREATE TABLE tenants (id TEXT PRIMARY KEY,status TEXT NOT NULL DEFAULT 'active')`,
		`CREATE TABLE billing_plan_purchases (
			order_id TEXT PRIMARY KEY,tenant_id TEXT NOT NULL,plan_code TEXT NOT NULL,months INTEGER NOT NULL,
			operator_id TEXT NOT NULL DEFAULT '',monthly_grant_micros INTEGER NOT NULL,grace_days INTEGER NOT NULL,starts_at INTEGER NOT NULL DEFAULT 0,
			ends_at INTEGER NOT NULL DEFAULT 0,next_grant_at INTEGER NOT NULL DEFAULT 0,grants_posted INTEGER NOT NULL DEFAULT 0)`,
	} {
		if _, err := db.Raw().Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Raw().Exec("INSERT INTO tenants (id) VALUES (?)", regressTenant); err != nil {
		t.Fatal(err)
	}
	verifyPrepaidTerms(t, ctx, svc)
}

func verifyPrepaidTerms(t *testing.T, ctx context.Context, svc *Service) {
	t.Helper()
	old := svc.nowFn
	defer func() { svc.nowFn = old }()
	start := time.Date(2028, 1, 31, 10, 30, 0, 0, time.UTC)
	now := start
	svc.nowFn = func() time.Time { return now }
	r := NewPaymentRouter(svc)
	p := NewHMACPaymentProvider("planrelay", "secret")
	r.Register(p)
	if _, err := r.CreatePlanCheckout(ctx, p.Name(), "yearly-plan-test", "pro", 12, 990); !errors.Is(err, ErrPlanQuote) {
		t.Fatal("stale price accepted", err)
	}
	q, err := r.CreatePlanCheckout(ctx, p.Name(), "one-year-plan-retry", "pro", 12, 11880)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := r.CreatePlanCheckout(ctx, p.Name(), "one-year-plan-retry", "pro", 12, 11880)
	if err != nil || retry.ID != q.ID {
		t.Fatalf("idempotency: %+v %v", retry, err)
	}
	if _, err := r.CreateCheckout(ctx, p.Name(), "one-year-plan-retry", 11880); !errors.Is(err, ErrPaymentOrderMismatch) {
		t.Fatal("reused wallet quote", err)
	}
	pay := func(order *CheckoutOrder, amount int64) (*PaymentProcessResult, error) {
		body := []byte(fmt.Sprintf(`{"external_order_id":%q,"external_event_id":%q,"amount_micros":%d,"currency":"USD"}`, order.ExternalID, "evt-"+order.ID, amount))
		return r.HandleWebhook(context.Background(), p.Name(), body, p.ComputeSignature(body))
	}
	first, err := pay(q, 118_800_000)
	if err != nil || first.AlreadyProcessed || first.BalanceAfterMicros != 5_000_000 {
		t.Fatalf("activate: %+v %v", first, err)
	}
	dup, err := pay(q, 118_800_000)
	if err != nil || !dup.AlreadyProcessed || dup.BalanceAfterMicros != 5_000_000 {
		t.Fatalf("replay: %+v %v", dup, err)
	}
	sub, err := svc.GetSubscription(ctx)
	if err != nil || sub.PlanCode != "pro" || sub.CurrentPeriodEnd == nil || !sub.CurrentPeriodEnd.Equal(start.AddDate(1, 0, 0)) {
		t.Fatalf("subscription: %+v %v", sub, err)
	}
	q2, err := r.CreatePlanCheckout(ctx, p.Name(), "following-team-month", "team", 1, 2990)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pay(q2, 29_900_000); err != nil {
		t.Fatal(err)
	}
	terms, err := svc.ListPurchasedTerms(ctx)
	if err != nil || len(terms) != 2 || terms[0].End != terms[1].Start || terms[1].Posted != 0 {
		t.Fatalf("queued term: %+v %v", terms, err)
	}
	for _, offset := range []struct {
		when    time.Time
		balance int64
	}{
		{time.Date(2028, 2, 28, 10, 30, 0, 0, time.UTC), 5_000_000},
		{time.Date(2028, 2, 29, 10, 30, 0, 0, time.UTC), 10_000_000},
		{time.Date(2028, 3, 31, 10, 30, 0, 0, time.UTC), 15_000_000},
		{time.Date(2029, 1, 31, 10, 30, 0, 0, time.UTC), 80_000_000},
	} {
		now = offset.when
		for range 2 {
			if err := svc.applyDuePlans(ctx); err != nil {
				t.Fatal(err)
			}
		}
		acc, err := svc.GetAccount(ctx)
		if err != nil || acc.AvailableBalanceMicros != offset.balance {
			t.Fatalf("date %s, balance: %+v %v", now, acc, err)
		}
	}
	sub, err = svc.GetSubscription(ctx)
	if err != nil || sub.PlanCode != "team" || sub.CurrentPeriodEnd.Day() != 28 {
		t.Fatalf("next plan: %+v %v", sub, err)
	}
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	firstManual, err := r.ConfirmOfflinePlan(ctx, "finance-owner", tid, "pro", "receipt-2029", 1, 990)
	if err != nil || firstManual.AlreadyProcessed {
		t.Fatalf("offline confirmation: %+v %v", firstManual, err)
	}
	repeated, err := r.ConfirmOfflinePlan(ctx, "finance-owner", tid, "pro", "receipt-2029", 1, 990)
	if err != nil || !repeated.AlreadyProcessed {
		t.Fatalf("offline replay: %+v %v", repeated, err)
	}
	var actor string
	if err := svc.platform.Raw().QueryRowContext(ctx, `SELECT operator_id FROM billing_plan_purchases WHERE tenant_id=? AND order_id=?`, tid, firstManual.OrderID).Scan(&actor); err != nil || actor != "finance-owner" {
		t.Fatal("operator proof", actor, err)
	}

}
