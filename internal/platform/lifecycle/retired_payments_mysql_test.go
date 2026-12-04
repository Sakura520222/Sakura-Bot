// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package lifecycle

import (
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/retiredpayments"
)

func TestMySQLRetiredPaymentReferencesAfterErasure(t *testing.T) {
	ctx := t.Context()
	db := openLifecycleMySQL(t)
	owner, tid, _ := lifecycleTenant(t, db, "retired-provider-evidence")
	_, other, _ := lifecycleTenant(t, db, "active-provider-evidence")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, query, args...)
		must(err)
	}
	oldKey := sha256.Sum256([]byte("retired-reference-old-fixture"))
	oldKeys, err := crypto.NewKeyRing("old", map[string][32]byte{"old": oldKey})
	must(err)
	objects, err := storage.NewLocalFSStorage(t.TempDir())
	must(err)
	svc := New(database.NewPlatformDB(db), database.DialectMySQL, objects, "retired-fixture", nil, "")
	svc.UseRetiredPaymentKeys(oldKeys)
	svc.FinancialRetentionDays = 14
	clock := time.Now().UTC().Truncate(time.Second)
	svc.now = func() time.Time { return clock }
	const amount = 20_000_000
	const order = `INSERT INTO payment_orders(id,tenant_id,provider,external_order_id,status,amount_micros,currency,retirement_closed_at)
		VALUES (?,?,?,?,?,?,?,?)`
	stripe, paddle, stars := database.NewUUIDv7Hex(), database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
	exec(order, stripe, tid, "stripe", "cs_fixture_retired", "failed", amount, "USD", clock.Unix())
	exec(order, database.NewUUIDv7Hex(), tid, "stripe", "cs_fixture_other_retired", "paid", amount, "USD", 0)
	exec(order, paddle, tid, "paddle", "txn_fixture_retired", "paid", amount, "USD", 0)
	exec(order, stars, tid, "telegram_stars", "fixture_invoice_retired", "paid", amount, "XTR", 0)
	exec(`INSERT INTO billing_stars_checkouts(order_id,tenant_id,bot_id,invoice_payload,query_id,charge_id)
		VALUES (?,?,456,'fixture_invoice_retired','approved-fictional-query','fixture_charge_retired')`, stars, tid)
	exec(order, database.NewUUIDv7Hex(), other, "stripe", "cs_fixture_active", "paid", amount, "USD", 0)
	must(svc.Schedule(owner, tid))
	state, err := svc.State(owner)
	must(err)
	clock = clock.Add(Cooling + time.Minute)
	for range 30 {
		worked, err := svc.Step(ctx)
		must(err)
		if !worked {
			break
		}
	}
	var tenants, refs int
	must(db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tenants WHERE id=?", tid).Scan(&tenants))
	must(db.QueryRowContext(ctx, "SELECT COUNT(*) FROM retired_payment_refs WHERE receipt=?", state.Receipt).Scan(&refs))
	if tenants != 0 || refs != 5 {
		t.Fatalf("erasure did not preserve the intended digests: tenant=%d refs=%d", tenants, refs)
	}
	newKeys, err := crypto.NewKeyRing("new", map[string][32]byte{
		"old": oldKey, "new": sha256.Sum256([]byte("retired-reference-new-fixture")),
	})
	must(err)
	after := retiredpayments.New(db, newKeys)
	sameStripe := retiredpayments.Reference{Kind: "session", ID: "cs_fixture_retired"}
	newIntent := retiredpayments.Reference{Kind: "intent", ID: "pi_fixture_late"}
	paddleRef := retiredpayments.Reference{Kind: "transaction", ID: "txn_fixture_retired"}
	record := func(event retiredpayments.Event, want bool) {
		t.Helper()
		matched, err := after.Record(ctx, event, clock)
		if matched != want || err != nil {
			t.Fatalf("record %s/%s matched=%v err=%v", event.Provider, event.Kind, matched, err)
		}
	}
	paid := retiredpayments.Event{Provider: "stripe", Kind: "paid", EventID: "evt_fixture_paid",
		Currency: "USD", AmountMicros: amount, References: []retiredpayments.Reference{sameStripe, newIntent}}
	record(paid, true)
	paid.EventID = "evt_fixture_paid_retry"
	record(paid, true)
	record(retiredpayments.Event{Provider: "stripe", Kind: "refund", EventID: "re_fixture_retired",
		Currency: "USD", AmountMicros: amount / 2, References: []retiredpayments.Reference{newIntent}}, true)
	record(retiredpayments.Event{Provider: "paddle", Kind: "paid", EventID: "evt_fixture_paddle_replay",
		Currency: "USD", AmountMicros: amount, References: []retiredpayments.Reference{paddleRef}}, true)
	starsRefund := retiredpayments.Event{Provider: "telegram_stars", Kind: "refund", EventID: "fixture_charge_retired",
		Currency: "XTR", AmountMicros: amount, References: []retiredpayments.Reference{{Kind: "charge", BotID: 999, ID: "fixture_charge_retired"}}}
	record(starsRefund, false)
	starsRefund.References[0].BotID = 456
	record(starsRefund, true)
	active := paid
	active.References = []retiredpayments.Reference{{Kind: "session", ID: "cs_fixture_active"}}
	record(active, false)
	ambiguous := paid
	ambiguous.References = []retiredpayments.Reference{sameStripe, {Kind: "session", ID: "cs_fixture_other_retired"}}
	if matched, err := after.Record(ctx, ambiguous, clock); matched || !errors.Is(err, retiredpayments.ErrMismatch) {
		t.Fatalf("different retired orders were merged: matched=%v err=%v", matched, err)
	}
	mismatch := paid
	mismatch.References = []retiredpayments.Reference{sameStripe}
	mismatch.AmountMicros++
	if matched, err := after.Record(ctx, mismatch, clock); matched || !errors.Is(err, retiredpayments.ErrMismatch) {
		t.Fatalf("wrong amounts were accepted: matched=%v err=%v", matched, err)
	}
	var events, wallets, orders, untouched int
	must(db.QueryRowContext(ctx, `SELECT COUNT(*) FROM erased_financial_records WHERE receipt=? AND category='late_provider_event'`,
		state.Receipt).Scan(&events))
	must(db.QueryRowContext(ctx, "SELECT COUNT(*) FROM billing_accounts WHERE tenant_id=?", tid).Scan(&wallets))
	must(db.QueryRowContext(ctx, "SELECT COUNT(*) FROM payment_orders WHERE tenant_id=?", tid).Scan(&orders))
	must(db.QueryRowContext(ctx, "SELECT COUNT(*) FROM payment_orders WHERE tenant_id=?", other).Scan(&untouched))
	if events != 3 || wallets != 0 || orders != 0 || untouched != 1 {
		t.Fatalf("late events=%d wallets=%d orders=%d active orders=%d", events, wallets, orders, untouched)
	}
	clock = clock.AddDate(0, 0, 14).Add(time.Second)
	record(paid, false)
}
