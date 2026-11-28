// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestMySQLPaddleAdjustments(t *testing.T) {
	withBillingMySQL(t, func(db *database.PlatformDB) {
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID})
		service := NewService(db, database.DialectMySQL)
		router := NewPaymentRouter(service)
		now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
		service.nowFn = func() time.Time { return now }
		const (
			txn      = "txn_00000000000000000000000001"
			refund   = "adj_00000000000000000000000002"
			dispute  = "adj_00000000000000000000000003"
			reversal = "adj_00000000000000000000000004"
			link     = "https://merchant.invalid/pay"
			secret   = "fixture-paddle-adjustments"
		)
		p, err := NewPaddleCheckout(PaddleConfig{
			APIKey: "sandbox-fixture", WebhookSecret: secret, ProductID: "pro_00000000000000000000000001",
			CheckoutURL: link, Environment: "sandbox",
		})
		if err != nil {
			t.Fatal(err)
		}
		p.now = func() time.Time { return now }
		router.Register(p)

		var payload atomic.Value
		var reads atomic.Int32
		snapshot := func(currency, adjustments string) {
			payload.Store(fmt.Sprintf(`{"data":{"id":%q,"status":"completed","currency_code":%q,"details":{"totals":{"grand_total":"11880","balance":"0"}},"adjustments":[%s]}}`, txn, currency, adjustments))
		}
		snapshot("USD", "")
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "Bearer sandbox-fixture" {
				t.Error("missing provider authorization")
			}
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/transactions":
				fmt.Fprintf(w, `{"data":{"id":%q,"status":"draft","currency_code":"USD","checkout":{"url":%q}}}`, txn, link+"?_ptxn="+txn)
			case req.Method == http.MethodGet && req.URL.Path == "/transactions/"+txn && req.URL.Query().Get("include") == "adjustments":
				reads.Add(1)
				fmt.Fprint(w, payload.Load().(string))
			default:
				t.Errorf("unexpected Paddle request: %s %s", req.Method, req.URL.Path)
				http.NotFound(w, req)
			}
		}))
		defer upstream.Close()
		p.apiOrigin = upstream.URL
		order, err := router.CreatePlanCheckout(ctx, p.Name(), "paddle-adjustment-fixture", "pro", 12, 11880)
		if err != nil {
			t.Fatal(err)
		}
		paid := []byte(fmt.Sprintf(`{"event_type":"transaction.completed","event_id":"evt_00000000000000000000000001","data":{"id":%q,"status":"completed","currency_code":"USD","details":{"totals":{"grand_total":"11880","balance":"0"}}}}`, txn))
		if res, err := router.HandleWebhook(ctx, p.Name(), paid, paddleTestSignature(secret, now, paid)); err != nil || res == nil || res.OrderID != order.ID {
			t.Fatalf("payment setup: %+v %v", res, err)
		}

		post := func(sequence int, id, action string, updated time.Time) {
			t.Helper()
			body := []byte(fmt.Sprintf(`{"event_type":"adjustment.updated","event_id":%q,"data":{"id":%q,"action":%q,"transaction_id":%q,"updated_at":%q}}`,
				fmt.Sprintf("evt_%026d", sequence), id, action, txn, updated.Format(time.RFC3339Nano)))
			if res, err := router.HandleWebhook(ctx, p.Name(), body, paddleTestSignature(secret, now, body)); err != nil || res != nil {
				t.Fatalf("enqueue adjustment: %+v %v", res, err)
			}
		}
		entry := func(id, action, state string, amount int64, updated time.Time) string {
			return fmt.Sprintf(`{"id":%q,"action":%q,"status":%q,"transaction_id":%q,"currency_code":"USD","updated_at":%q,"totals":{"total":%q,"currency_code":"USD"}}`,
				id, action, state, txn, updated.Format(time.RFC3339Nano), fmt.Sprint(amount))
		}
		run := func(expected error) {
			t.Helper()
			if err := router.ProcessRecurring(ctx); !errors.Is(err, expected) {
				t.Fatalf("process adjustments: %v, want %v", err, expected)
			}
		}
		accounting := func(loss int64, term string, movements int) {
			t.Helper()
			summary, err := router.Summary(ctx)
			if err != nil || len(summary.Orders) != 1 || summary.Orders[0].Loss != loss || summary.Orders[0].TermState != term {
				t.Fatalf("payment summary: %+v %v", summary.Orders, err)
			}
			var n int
			if err = db.Raw().QueryRow(`SELECT COUNT(*) FROM billing_payment_movements WHERE tenant_id=? AND order_id=?`, tenant.DefaultTenantID, order.ID).Scan(&n); err != nil || n != movements {
				t.Fatalf("movement count: %d, want %d: %v", n, movements, err)
			}
		}
		wait := now
		post(2, refund, "refund", wait)
		run(errPaddleAdjustmentPending)
		accounting(0, "", 0)
		snapshot("USD", entry(refund, "refund", "pending_approval", 300, wait))
		now = now.Add(time.Minute)
		run(nil)
		accounting(0, "", 0)

		approved := now
		post(3, refund, "refund", approved)
		run(errPaddleAdjustmentPending)
		savedRefund := entry(refund, "refund", "approved", 300, approved)
		snapshot("USD", savedRefund)
		now = now.Add(time.Minute)
		run(nil)
		accounting(3_000_000, "review", 1)
		before := reads.Load()
		post(3, refund, "refund", approved)
		run(nil)
		if reads.Load() != before {
			t.Fatal("identical notification requeued an already reconciled transaction")
		}
		post(2, refund, "refund", wait)
		run(nil)
		accounting(3_000_000, "review", 1)

		snapshot("USD", savedRefund+","+entry(dispute, "chargeback", "approved", 400, now))
		post(4, dispute, "chargeback", now)
		run(nil)
		accounting(7_000_000, "review", 2)
		now = now.Add(time.Minute)
		post(5, reversal, "chargeback_reverse", now)
		run(errPaddleAdjustmentPending)
		lastSnapshot := savedRefund + "," + entry(dispute, "chargeback", "reversed", 400, now) + "," + entry(reversal, "chargeback_reverse", "approved", 400, now)
		snapshot("USD", lastSnapshot)
		now = now.Add(time.Minute)
		run(nil)
		accounting(3_000_000, "review", 3)

		post(6, reversal, "chargeback_reverse", now.Add(-time.Minute))
		snapshot("EUR", lastSnapshot)
		run(ErrPaymentOrderMismatch)
		accounting(3_000_000, "review", 3)
		if err := router.RetryAdjustment(ctx, txn); err != nil {
			t.Fatal(err)
		}
		snapshot("USD", lastSnapshot)
		run(nil)
		reviews, err := router.Reviews(ctx)
		if err != nil || len(reviews) != 1 || reviews[0].Kind != "subscription" || reviews[0].ID != order.ID {
			t.Fatalf("term review: %+v %v", reviews, err)
		}
		if err = router.DecideTermReversal(ctx, order.ID, "end", "CASE-42", "operator", reviews[0].Revision-1); !errors.Is(err, ErrPaymentOrderMismatch) {
			t.Fatalf("stale term decision: %v", err)
		}
		if err = router.DecideTermReversal(ctx, order.ID, "end", "CASE-42", "operator", reviews[0].Revision); err != nil {
			t.Fatal(err)
		}
		accounting(3_000_000, "ended", 4)
		sub, err := service.GetSubscription(ctx)
		if err != nil || sub.PlanCode != "free" {
			t.Fatalf("ended term remained active: %+v %v", sub, err)
		}
	})
}
