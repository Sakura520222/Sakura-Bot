// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package billing

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestMySQLStripeRetiredPaymentEvents(t *testing.T) {
	withBillingMySQL(t, func(db *database.PlatformDB) {
		ctx := t.Context()
		now := time.Now().UTC()
		canonicalDispute := `{"id":"du_retired_fixture","status":"lost","currency":"usd","amount":170,
			"payment_intent":"pi_retired_paid","balance_transactions":[{"amount":-170,"currency":"usd"}]}`
		router := stripeCheckoutFixtureRouter(t, db, func() time.Time { return now }, func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet {
				return nil, fmt.Errorf("unexpected Stripe fixture request: %s %s", req.Method, req.URL.Path)
			}
			var body string
			switch req.URL.Path {
			case "/v1/refunds/re_retired_fixture":
				body = `{"id":"re_retired_fixture","status":"succeeded","currency":"usd","amount":120,"payment_intent":"pi_retired_paid"}`
			case "/v1/refunds/re_unrelated_fixture":
				body = `{"id":"re_unrelated_fixture","status":"succeeded","currency":"usd","amount":120,"payment_intent":"pi_unrelated_fixture"}`
			case "/v1/disputes/du_retired_fixture":
				body = canonicalDispute
			case "/v1/checkout/sessions":
				switch req.URL.Query().Get("payment_intent") {
				case "pi_retired_paid":
					body = `{"data":[{"id":"cs_retired_paid","mode":"payment","currency":"usd","payment_status":"paid",
						"amount_total":500,"payment_intent":"pi_retired_paid","metadata":{"sakura_product":"wallet"}}]}`
				case "pi_unrelated_fixture":
					body = `{"data":[]}`
				}
			}
			if body == "" {
				return nil, fmt.Errorf("unexpected Stripe fixture path: %s", req.URL.Path)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		provider, _ := router.hasProvider(PaymentProviderStripe)
		stripe := provider.(*StripeCheckout)
		const amount = 5_000_000
		awaiting := seedRetiredPaymentForTest(t, router, PaymentProviderStripe, "USD", amount, false,
			retiredPaymentReference{Kind: "session", ID: "cs_retired_unpaid"})
		settled := seedRetiredPaymentForTest(t, router, PaymentProviderStripe, "USD", amount, true,
			retiredPaymentReference{Kind: "session", ID: "cs_retired_paid"},
			retiredPaymentReference{Kind: "intent", ID: "pi_retired_paid"})
		auto := seedRetiredPaymentForTest(t, router, PaymentProviderStripe, "USD", amount, false,
			retiredPaymentReference{Kind: "intent", ID: "pi_retired_auto"})
		relayKey := strings.Repeat("1", 64)
		relayReceipt := seedRetiredPaymentForTest(t, router, PaymentProviderStripe, "USD", amount, false,
			retiredPaymentReference{Kind: "relay_order", ID: relayKey})

		deliver := func(kind, id, object string) (*PaymentProcessResult, error) {
			t.Helper()
			body := []byte(fmt.Sprintf(`{"type":%q,"id":%q,"data":{"object":%s}}`, kind, id, object))
			return router.HandleStripeWebhook(ctx, body, stripeDurabilitySignature(now, body), true)
		}
		checkout := func(session, intent string, cents int) string {
			return fmt.Sprintf(`{"id":%q,"mode":"payment","currency":"usd","payment_status":"paid","amount_total":%d,
				"payment_intent":%q,"client_reference_id":%q,"metadata":{"sakura_product":"wallet"}}`,
				session, cents, intent, stripeCheckoutClaimPrefix+strings.Repeat("2", 64))
		}
		for range 2 {
			out, err := deliver("checkout.session.completed", "evt_late_checkout", checkout("cs_retired_unpaid", "pi_late_checkout", 500))
			if err != nil || out != nil {
				t.Fatalf("retired checkout callback: %+v %v", out, err)
			}
		}
		if out, err := deliver("checkout.session.completed", "evt_old_paid", checkout("cs_retired_paid", "pi_retired_paid", 500)); err != nil || out != nil {
			t.Fatalf("old paid replay: %+v %v", out, err)
		}
		if _, err := deliver("checkout.session.completed", "evt_unrelated_paid", checkout("cs_unrelated_paid", "pi_unrelated_paid", 500)); !errors.Is(err, ErrPaymentOrderNotFound) {
			t.Fatalf("unknown Stripe checkout was acknowledged: %v", err)
		}
		if _, err := deliver("checkout.session.completed", "evt_wrong_amount", checkout("cs_retired_unpaid", "pi_late_checkout", 501)); err == nil {
			t.Fatal("unexpectedly acknowledged a mismatched retired payment amount")
		}
		autoEvent := `{"id":"pi_retired_auto","currency":"usd","amount_received":500,"metadata":{"sakura_product":"auto_topup"}}`
		if _, err := deliver("payment_intent.processing", "evt_auto_processing", autoEvent); !errors.Is(err, ErrPaymentOrderNotFound) {
			t.Fatalf("an unsettled auto intent was recorded as paid: %v", err)
		}
		if out, err := deliver("payment_intent.succeeded", "evt_auto_late", autoEvent); err != nil || out != nil {
			t.Fatalf("retired auto intent: %+v %v", out, err)
		}
		stripe.WithRelaySecret("fixture-retired-stripe-relay")
		body := []byte(fmt.Sprintf(`{"external_order_id":%q,"external_event_id":"relay-late","amount_micros":%d,"currency":"USD"}`, relayKey, amount))
		if out, err := router.HandleStripeWebhook(ctx, body, stripe.relay.ComputeSignature(body), false); err != nil || out != nil {
			t.Fatalf("retired relay order: %+v %v", out, err)
		}
		if _, err := router.HandleStripeWebhook(ctx, body, stripe.relay.ComputeSignature([]byte("different signed body")), false); !errors.Is(err, ErrInvalidPaymentSignature) {
			t.Fatalf("invalid signature reached retired lookup: %v", err)
		}

		deliverAdjustment := func(kind, event, object string) {
			t.Helper()
			if out, err := deliver(kind, event, fmt.Sprintf(`{"id":%q}`, object)); err != nil || out != nil {
				t.Fatalf("adjustment receipt: %+v %v", out, err)
			}
			if err := router.reconcileAdjustment(ctx, stripe, object); err != nil {
				t.Fatal(err)
			}
		}
		deliverAdjustment("refund.updated", "evt_retired_refund", "re_retired_fixture")
		deliverAdjustment("refund.updated", "evt_retired_refund_again", "re_retired_fixture")
		deliverAdjustment("charge.dispute.created", "evt_retired_dispute", "du_retired_fixture")
		canonicalDispute = `{"id":"du_retired_fixture","status":"won","currency":"usd","amount":170,
			"payment_intent":"pi_retired_paid","balance_transactions":[{"amount":-170,"currency":"usd"},{"amount":170,"currency":"usd"}]}`
		deliverAdjustment("charge.dispute.funds_reinstated", "evt_retired_reversal", "du_retired_fixture")
		deliverAdjustment("refund.updated", "evt_unrelated_refund", "re_unrelated_fixture")

		checkCount := func(want int, query string, args ...any) {
			t.Helper()
			var count int
			if err := db.Raw().QueryRowContext(ctx, query, args...).Scan(&count); err != nil || count != want {
				t.Fatalf("count %d, want %d: %v", count, want, err)
			}
		}
		for _, item := range []struct {
			receipt, kind string
			amount        int64
		}{
			{awaiting, "paid", amount}, {auto, "paid", amount}, {relayReceipt, "paid", amount},
			{settled, "refund", 1_200_000}, {settled, "dispute", 1_700_000}, {settled, "dispute_reversal", 1_700_000},
		} {
			checkCount(1, `SELECT COUNT(*) FROM erased_financial_records WHERE receipt=? AND category='late_provider_event'
				AND event_type=? AND amount_micros=? AND balance_micros=0 AND currency='USD' AND provider='stripe'`,
				item.receipt, item.kind, item.amount)
		}
		checkCount(6, `SELECT COUNT(*) FROM erased_financial_records WHERE category='late_provider_event'`)
		checkCount(0, `SELECT COUNT(*) FROM billing_stripe_adjustments WHERE object_id IN ('re_retired_fixture','du_retired_fixture')`)
		checkCount(1, `SELECT COUNT(*) FROM billing_stripe_adjustments WHERE object_id='re_unrelated_fixture' AND tenant_id IS NULL AND state='unrelated'`)
		checkCount(0, `SELECT COUNT(*) FROM payment_orders WHERE external_order_id IN ('cs_retired_unpaid','cs_retired_paid',?)`, relayKey)
		checkCount(0, `SELECT COUNT(*) FROM usage_ledger WHERE tenant_id=? AND entry_type='topup'`, tenant.DefaultTenantID)

		// A live binding always wins, even in a fixture with a stale retired reference.
		active := tenant.WithContext(ctx, tenant.Context{TenantID: tenant.DefaultTenantID})
		liveOrder, err := router.RecordOrder(active, PaymentProviderStripe, "cs_live_fixture", amount)
		if err != nil {
			t.Fatal(err)
		}
		stale := seedRetiredPaymentForTest(t, router, PaymentProviderStripe, "USD", amount, false,
			retiredPaymentReference{Kind: "session", ID: "cs_live_fixture"})
		if _, err := deliver("checkout.session.completed", "evt_live_bad_claim", checkout("cs_live_fixture", "", 500)); !errors.Is(err, ErrPaymentOrderNotFound) {
			t.Fatalf("the retired reference bypassed a live checkout with a missing claim: %v", err)
		}
		out, err := deliver("checkout.session.completed", "evt_live_fixture", `{"id":"cs_live_fixture","mode":"payment",
			"currency":"usd","payment_status":"paid","amount_total":500,"metadata":{"sakura_product":"wallet"}}`)
		if err != nil || out == nil || out.OrderID != liveOrder || out.ReviewRequired || out.BalanceAfterMicros != amount {
			t.Fatalf("live payment bypassed normal settlement: %+v %v", out, err)
		}
		checkCount(0, `SELECT COUNT(*) FROM erased_financial_records WHERE receipt=? AND category='late_provider_event'`, stale)
	})
}
