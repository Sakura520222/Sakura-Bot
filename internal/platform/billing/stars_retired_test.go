// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"errors"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func TestMySQLRetiredStarsReceipts(t *testing.T) {
	withBillingMySQL(t, func(db *database.PlatformDB) {
		ctx := t.Context()
		r := NewPaymentRouter(NewService(db, database.DialectMySQL))
		receiver, err := NewStarsReceiptReceiver("123:fixture", "", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Register(receiver)
		const bot, buyer, stars = 123, 4242, 600
		const charge, oldCharge, foreignCharge = "fixture-late-stars-charge", "fixture-old-stars-charge", "fixture-foreign-stars-charge"
		invoice, oldInvoice, foreignInvoice := "stars_"+strings.Repeat("a", 64), "stars_"+strings.Repeat("b", 64), "stars_"+strings.Repeat("c", 64)
		retained := seedRetiredPaymentForTest(t, r, PaymentProviderTelegramStars, "XTR", stars*starsMicros, false,
			retiredPaymentReference{Kind: "invoice", ID: invoice, BotID: bot})
		previouslyPaid := seedRetiredPaymentForTest(t, r, PaymentProviderTelegramStars, "XTR", stars*starsMicros, true,
			retiredPaymentReference{Kind: "invoice", ID: oldInvoice, BotID: bot}, retiredPaymentReference{Kind: "charge", ID: oldCharge, BotID: bot})
		foreign := seedRetiredPaymentForTest(t, r, PaymentProviderTelegramStars, "XTR", stars*starsMicros, false,
			retiredPaymentReference{Kind: "invoice", ID: foreignInvoice, BotID: bot + 1}, retiredPaymentReference{Kind: "charge", ID: foreignCharge, BotID: bot + 1})

		ledgerCounts := func() [4]int {
			t.Helper()
			var n [4]int
			err := db.Raw().QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM payment_orders),
				(SELECT COUNT(*) FROM billing_stars_checkouts), (SELECT COUNT(*) FROM billing_accounts), (SELECT COUNT(*) FROM usage_ledger)`).
				Scan(&n[0], &n[1], &n[2], &n[3])
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := ledgerCounts()
		count := func(receipt, kind string) int {
			t.Helper()
			var n int
			err := db.Raw().QueryRowContext(ctx, `SELECT COUNT(*) FROM erased_financial_records
				WHERE receipt=? AND category='late_provider_event' AND event_type=? AND provider='telegram_stars' AND currency='XTR'`, receipt, kind).Scan(&n)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		record := func(payer int64, invoiceID, chargeID string, total int64, refund bool) error {
			return r.RecordStarsReceipt(ctx, bot, payer, StarsReceipt{InvoicePayload: invoiceID, Currency: "XTR", Total: total, ChargeID: chargeID}, refund)
		}
		if err := record(buyer, foreignInvoice, foreignCharge, stars, false); !errors.Is(err, ErrPaymentOrderNotFound) {
			t.Fatalf("a different Bot's retained references matched: %v", err)
		}
		if err := record(buyer, "stars_"+strings.Repeat("d", 64), "unknown-fixture-charge", stars, false); !errors.Is(err, ErrPaymentOrderNotFound) {
			t.Fatalf("an otherwise plausible unbound receipt matched: %v", err)
		}
		if err := record(buyer, invoice, charge, stars+1, false); err == nil || count(retained, "paid") != 0 {
			t.Fatalf("receipt with an inconsistent amount was retained: %v", err)
		}
		for range 2 {
			if err := record(buyer, invoice, charge, stars, false); err != nil {
				t.Fatal(err)
			}
		}
		partner := &starsHistoryPartner{Type: "user", TransactionType: "invoice_payment"}
		partner.User.ID = buyer
		// History may carry only the charge. It can now match the alias bound
		// by the earlier verified invoice receipt, with no payer/amount lookup.
		if err := r.reconcileStarsEntry(ctx, bot, starsHistoryEntry{ID: charge, Amount: stars, Receiver: partner}); err != nil {
			t.Fatal(err)
		}
		if err := record(0, invoice, charge, stars, true); err != nil {
			t.Fatal(err)
		}
		if paid, refunds := count(retained, "paid"), count(retained, "refund"); paid != 1 || refunds != 1 {
			t.Fatalf("wrong evidence totals after cross-transport replays: paid=%d refunds=%d", paid, refunds)
		}
		if err := record(buyer, oldInvoice, oldCharge, stars, false); err != nil {
			t.Fatal(err)
		}
		if old, wrongBot := count(previouslyPaid, "paid"), count(foreign, "paid"); old != 0 || wrongBot != 0 {
			t.Fatalf("old payment or foreign Bot created fresh evidence: %d/%d", old, wrongBot)
		}
		if after := ledgerCounts(); after != before {
			t.Fatalf("retired receipt re-created a live record: before=%v after=%v", before, after)
		}
	})
}
