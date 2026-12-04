// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func TestMySQLPaddleRetiredEvents(t *testing.T) {
	withBillingMySQL(t, func(db *database.PlatformDB) {
		ctx := t.Context()
		now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
		const (
			secret       = "fixture-retired-paddle-webhook"
			paidTxn      = "txn_00000000000000000000000001"
			retiredTxn   = "txn_00000000000000000000000002"
			unrelatedTxn = "txn_00000000000000000000000003"
			amount       = 9_900_000
		)
		p, err := NewPaddleCheckout(PaddleConfig{
			APIKey: "sandbox-fixture", WebhookSecret: secret, ProductID: "pro_00000000000000000000000001",
			CheckoutURL: "https://merchant.invalid/pay", Environment: "sandbox",
		})
		if err != nil {
			t.Fatal(err)
		}
		p.now = func() time.Time { return now }
		p.client.Transport = retirementCheckoutTransport(t, nil)
		s := NewService(db, database.DialectMySQL)
		router := NewPaymentRouter(s)
		router.Register(p)
		priorReceipt := seedRetiredPaymentForTest(t, router, p.Name(), "USD", amount, true,
			retiredPaymentReference{Kind: "transaction", ID: paidTxn})
		lateReceipt := seedRetiredPaymentForTest(t, router, p.Name(), "USD", amount, false,
			retiredPaymentReference{Kind: "transaction", ID: retiredTxn})

		paid := func(id int, transaction string) []byte {
			return []byte(fmt.Sprintf(`{"event_type":"transaction.completed","event_id":"evt_%026d","data":{"id":%q,
				"status":"completed","currency_code":"USD","details":{"totals":{"grand_total":"990","balance":"0"}}}}`,
				id, transaction))
		}
		adjustment := func(event, object int, transaction, action, status, cents string) []byte {
			return []byte(fmt.Sprintf(`{"event_type":"adjustment.updated","event_id":"evt_%026d","data":{"id":"adj_%026d",
				"transaction_id":%q,"action":%q,"status":%q,"updated_at":%q,"currency_code":"USD",
				"totals":{"total":%q,"currency_code":"USD"}}}`,
				event, object, transaction, action, status, now.Format(time.RFC3339), cents))
		}
		send := func(body []byte) {
			t.Helper()
			if res, err := router.HandleWebhook(ctx, p.Name(), body, paddleTestSignature(secret, now, body)); err != nil || res != nil {
				t.Fatalf("expected an anonymous acknowledgement: %+v %v", res, err)
			}
		}
		latePaid := paid(1, retiredTxn)
		if res, err := router.HandleWebhook(ctx, p.Name(), latePaid, paddleTestSignature("wrong-secret", now, latePaid)); !errors.Is(err, ErrInvalidPaymentSignature) || res != nil {
			t.Fatalf("invalid signature: %+v %v", res, err)
		}
		send(paid(2, unrelatedTxn))
		send(paid(3, paidTxn))
		send(adjustment(4, 1, paidTxn, "refund", "pending_approval", "300"))
		send(adjustment(5, 2, unrelatedTxn, "chargeback", "approved", "400"))
		send(adjustment(6, 3, paidTxn, "refund", "rejected", "300"))
		send(adjustment(7, 4, paidTxn, "chargeback", "reversed", "400"))
		var count int
		if err := db.Raw().QueryRowContext(ctx, "SELECT COUNT(*) FROM erased_financial_records WHERE category='late_provider_event' AND provider='paddle'").Scan(&count); err != nil || count != 0 {
			t.Fatalf("ignored or unsigned events changed the evidence: count=%d err=%v", count, err)
		}

		refund := adjustment(8, 1, paidTxn, "refund", "approved", "300")
		dispute := adjustment(9, 4, paidTxn, "chargeback", "approved", "400")
		reversal := adjustment(10, 5, paidTxn, "chargeback_reverse", "approved", "400")
		for _, body := range [][]byte{latePaid, latePaid, refund, refund, dispute, dispute, reversal, reversal} {
			send(body)
		}

		rows, err := db.Raw().QueryContext(ctx, `SELECT receipt,event_type,amount_micros,record_ref,currency FROM erased_financial_records
			WHERE category='late_provider_event' AND provider='paddle'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		type evidence struct {
			receipt string
			amount  int64
		}
		want := map[string]evidence{
			"paid": {lateReceipt, amount}, "refund": {priorReceipt, 3_000_000},
			"dispute": {priorReceipt, 4_000_000}, "dispute_reversal": {priorReceipt, 4_000_000},
		}
		for rows.Next() {
			var got evidence
			var kind, ref, currency string
			if err := rows.Scan(&got.receipt, &kind, &got.amount, &ref, &currency); err != nil {
				t.Fatal(err)
			}
			if expected, ok := want[kind]; !ok || got != expected || currency != "USD" || ref == "" ||
				strings.Contains(ref, "txn_") || strings.Contains(ref, "evt_") || strings.Contains(ref, "adj_") {
				t.Fatalf("unexpected or identifying retired event: kind=%s evidence=%+v currency=%s ref=%q", kind, got, currency, ref)
			}
			delete(want, kind)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(want) != 0 {
			t.Fatalf("missing retired event evidence: %v", want)
		}
		for _, query := range []string{
			"SELECT COUNT(*) FROM payment_orders WHERE provider='paddle'",
			"SELECT COUNT(*) FROM billing_paddle_adjustments",
		} {
			if err := db.Raw().QueryRowContext(ctx, query).Scan(&count); err != nil || count != 0 {
				t.Fatalf("late events recreated tenant billing rows: count=%d err=%v", count, err)
			}
		}
	})
}
