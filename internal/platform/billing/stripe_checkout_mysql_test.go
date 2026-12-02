// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

const stripeDurabilitySecret = "whsec_checkout_fixture"

func stripeCheckoutFixtureRouter(t *testing.T, pdb *database.PlatformDB, now func() time.Time, transport stripeTransport) *PaymentRouter {
	t.Helper()
	provider, err := NewStripeCheckout("sk_test_checkout_fixture", stripeDurabilitySecret, "https://billing.example/return")
	if err != nil {
		t.Fatal(err)
	}
	provider.now = now
	provider.httpClient.Transport = transport
	service := NewService(pdb, database.DialectMySQL)
	service.nowFn = now
	router := NewPaymentRouter(service)
	router.Register(provider)
	return router
}

func TestMySQLStripeCheckoutDurability(t *testing.T) {
	const legacySession = "cs_test_checkout_before_v73"
	const legacyIntent = "pi_test_checkout_before_v73"
	legacyPaidAt := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	var legacyTenant, legacyOrder string
	seedV72 := func(pdb *database.PlatformDB) {
		t.Helper()
		ctx := t.Context()
		tenantRecord, _, err := tenantstore.NewRepository(pdb).CreateTenant(ctx, "stripe-before-v73", "Stripe before V73", "en-US", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		legacyTenant = tenantRecord.ID
		scope := tenant.WithContext(ctx, tenant.Context{TenantID: legacyTenant})
		service := NewService(pdb, database.DialectMySQL)
		service.nowFn = func() time.Time { return legacyPaidAt.Add(-time.Hour) }
		router := NewPaymentRouter(service)
		legacyOrder, err = router.RecordOrder(scope, PaymentProviderStripe, legacySession, 3_700_000)
		if err != nil {
			t.Fatal(err)
		}
	}
	withBillingMySQLMigration(t, 72, seedV72, func(pdb *database.PlatformDB) {
		t.Run("pre-V73 native checkout settles without a claim", func(t *testing.T) {
			router := stripeCheckoutFixtureRouter(t, pdb, func() time.Time { return legacyPaidAt }, func(req *http.Request) (*http.Response, error) {
				t.Errorf("historical checkout unexpectedly called Stripe: %s", req.URL.Path)
				return nil, errors.New("unexpected Stripe request")
			})
			body := []byte(fmt.Sprintf(`{"type":"checkout.session.completed","id":"evt_checkout_before_v73","data":{"object":{
				"id":%q,"mode":"payment","currency":"usd","payment_status":"paid","amount_total":370,
				"payment_intent":%q,"metadata":{"sakura_product":"wallet"}
			}}}`, legacySession, legacyIntent))
			signature := stripeDurabilitySignature(legacyPaidAt, body)
			for _, replay := range []bool{false, true} {
				result, err := router.HandleStripeWebhook(t.Context(), body, signature, true)
				if err != nil || result == nil || result.OrderID != legacyOrder || result.BalanceAfterMicros != 3_700_000 ||
					result.AlreadyProcessed != replay {
					t.Fatalf("V72 callback after upgrade, replay=%t: %+v %v", replay, result, err)
				}
			}
			var status, intent string
			var claims int
			err := pdb.Raw().QueryRowContext(t.Context(), `SELECT o.status,l.intent_id,
				(SELECT COUNT(*) FROM billing_stripe_checkouts c WHERE c.tenant_id=o.tenant_id)
				FROM payment_orders o JOIN billing_stripe_links l ON l.order_id=o.id AND l.tenant_id=o.tenant_id
				WHERE o.tenant_id=? AND o.id=?`, legacyTenant, legacyOrder).Scan(&status, &intent, &claims)
			if err != nil || status != "paid" || intent != legacyIntent || claims != 0 {
				t.Fatalf("historical checkout changed after V73: %q %q claims=%d %v", status, intent, claims, err)
			}
		})

		t.Run("concurrent replay uses one persisted order", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID}), 12*time.Second)
			defer cancel()
			now := func() time.Time { return time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC) }
			const key = "durable-stripe-replay"
			var calls atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			upstream := stripeTransport(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) != 1 {
					return nil, errors.New("replayed checkout unexpectedly reached Stripe")
				}
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(
					`{"id":"cs_test_durable_replay","url":"https://checkout.stripe.com/c/pay/cs_test_durable_replay"}`))}, nil
			})
			first := stripeCheckoutFixtureRouter(t, pdb, now, upstream)
			type outcome struct {
				order *CheckoutOrder
				err   error
			}
			done := make(chan outcome, 1)
			go func() {
				order, err := first.CreateCheckout(ctx, PaymentProviderStripe, key, 990)
				done <- outcome{order, err}
			}()
			select {
			case <-entered:
			case result := <-done:
				t.Fatalf("checkout ended before sending the fixture POST: %+v", result)
			case <-ctx.Done():
				t.Fatal("checkout did not reach the fixture POST")
			}

			restarted := stripeCheckoutFixtureRouter(t, pdb, now, upstream)
			if order, err := restarted.CreateCheckout(ctx, PaymentProviderStripe, key, 990); order != nil || !errors.Is(err, ErrCheckoutPending) || calls.Load() != 1 {
				t.Fatalf("same key while first request is in flight: %+v %v, %d POSTs", order, err, calls.Load())
			}
			unblock()
			var firstOrder *CheckoutOrder
			select {
			case result := <-done:
				if result.err != nil || result.order == nil || result.order.ExternalID != "cs_test_durable_replay" || result.order.URL == "" {
					t.Fatalf("initial checkout: %+v %v", result.order, result.err)
				}
				firstOrder = result.order
			case <-ctx.Done():
				t.Fatal("initial checkout did not finish")
			}
			afterRestart := func() time.Time { return now().Add(48 * time.Hour) }
			restarted = stripeCheckoutFixtureRouter(t, pdb, afterRestart, upstream)
			if replay, err := restarted.CreateCheckout(ctx, PaymentProviderStripe, key, 990); err != nil || replay == nil || *replay != *firstOrder {
				t.Fatalf("durable replay after Stripe's key retention window: %+v %v", replay, err)
			}
			if _, err := restarted.CreateCheckout(ctx, PaymentProviderStripe, key, 500); !errors.Is(err, ErrPaymentOrderMismatch) {
				t.Fatalf("same key with a changed amount: %v", err)
			}
			if _, err := restarted.CreatePlanCheckout(ctx, PaymentProviderStripe, key, "pro", 1, 990); !errors.Is(err, ErrPaymentOrderMismatch) {
				t.Fatalf("same key changed from wallet to a plan: %v", err)
			}
			relay := NewPaymentRouter(restarted.billing)
			relay.Register(NewHMACPaymentProvider(PaymentProviderStripe, "fixture_relay_secret"))
			if replay, err := relay.CreateCheckout(ctx, PaymentProviderStripe, key, 990); err != nil || replay == nil || *replay != *firstOrder {
				t.Fatalf("relay-only mode did not retain the existing native checkout: %+v %v", replay, err)
			}
			const relayKey = "durable-stripe-existing-relay"
			relayOrder, err := relay.CreateCheckout(ctx, PaymentProviderStripe, relayKey, 600)
			if err != nil || relayOrder == nil || relayOrder.ExternalID == "" {
				t.Fatalf("initial relay checkout: %+v %v", relayOrder, err)
			}
			if replay, err := restarted.CreateCheckout(ctx, PaymentProviderStripe, relayKey, 600); err != nil || replay == nil || *replay != *relayOrder {
				t.Fatalf("native mode did not retain the existing relay checkout: %+v %v", replay, err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("same key made %d Stripe POSTs, want 1", got)
			}
		})

		t.Run("uncertain creation replays only within the safe window", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID}), 12*time.Second)
			defer cancel()
			start := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
			clock := start
			now := func() time.Time { return clock }
			const key = "durable-stripe-unknown"
			var requests []struct{ key, body string }
			upstream := stripeTransport(func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				requests = append(requests, struct{ key, body string }{req.Header.Get("Idempotency-Key"), string(body)})
				return nil, context.DeadlineExceeded
			})
			retry := func() *PaymentRouter {
				t.Helper()
				router := stripeCheckoutFixtureRouter(t, pdb, now, upstream)
				if order, err := router.CreateCheckout(ctx, PaymentProviderStripe, key, 500); order != nil || !errors.Is(err, ErrCheckoutPending) {
					t.Fatalf("ambiguous checkout: %+v %v", order, err)
				}
				return router
			}
			retry()
			clock = start.Add(time.Hour)
			retry()
			if len(requests) != 2 || requests[0].key == "" || requests[0] != requests[1] {
				t.Fatalf("early retry did not preserve the same Stripe POST: %+v", requests)
			}
			form, err := url.ParseQuery(requests[0].body)
			if err != nil {
				t.Fatal(err)
			}
			ref := form.Get("client_reference_id")
			digest, ok := strings.CutPrefix(ref, "sakura_")
			var reserved int
			err = pdb.Raw().QueryRowContext(ctx, `SELECT COUNT(*) FROM billing_stripe_checkouts
				WHERE tenant_id=? AND request_key=? AND amount_micros=?`, tenant.DefaultTenantID, digest, 5_000_000).Scan(&reserved)
			if !ok || len(digest) != 64 || err != nil || reserved != 1 {
				t.Fatalf("Stripe reference was not pinned to a durable quote: %q, %d, %v", ref, reserved, err)
			}
			clock = start.Add(21 * time.Hour)
			router := retry()
			if len(requests) != 2 {
				t.Fatalf("expired idempotency window made %d Stripe POSTs", len(requests))
			}
			deliver := func(event, session string, cents int) (*PaymentProcessResult, error) {
				body := []byte(fmt.Sprintf(`{"type":"checkout.session.completed","id":%q,"data":{"object":{
					"id":%q,"mode":"payment","currency":"usd","payment_status":"paid","amount_total":%d,
					"client_reference_id":%q,"metadata":{"sakura_product":"wallet"}
				}}}`, event, session, cents, ref))
				return router.HandleWebhook(ctx, PaymentProviderStripe, body, stripeDurabilitySignature(clock, body))
			}
			const session = "cs_test_recovered_durable_checkout"
			if _, err := deliver("evt_durable_wrong_amount", session, 501); !errors.Is(err, ErrPaymentOrderMismatch) {
				t.Fatalf("callback replaced the reserved checkout amount: %v", err)
			}
			paid, err := deliver("evt_durable_paid", session, 500)
			if err != nil || paid == nil || paid.OrderID == "" || paid.AlreadyProcessed || paid.BalanceAfterMicros != 5_000_000 {
				t.Fatalf("paid callback did not recover the ambiguous checkout: %+v %v", paid, err)
			}
			for _, event := range []string{"evt_durable_paid", "evt_durable_second_delivery"} {
				replay, err := deliver(event, session, 500)
				if err != nil || replay == nil || replay.OrderID != paid.OrderID || !replay.AlreadyProcessed || replay.BalanceAfterMicros != paid.BalanceAfterMicros {
					t.Fatalf("replayed recovered callback credited again: %+v %v", replay, err)
				}
			}
			if _, err := deliver("evt_durable_other_session", "cs_test_another_durable_checkout", 500); !errors.Is(err, ErrPaymentOrderMismatch) {
				t.Fatalf("second session replaced the recovered claim: %v", err)
			}
			resumed, err := router.CreateCheckout(ctx, PaymentProviderStripe, key, 500)
			if err != nil || resumed == nil || resumed.ID != paid.OrderID || resumed.Status != "paid" || resumed.URL != "" {
				t.Fatalf("checkout retry could not recover the paid outcome: %+v %v", resumed, err)
			}
			var paidOrders int
			err = pdb.Raw().QueryRowContext(ctx, "SELECT COUNT(*) FROM payment_orders WHERE tenant_id=? AND id=? AND status='paid'",
				tenant.DefaultTenantID, paid.OrderID).Scan(&paidOrders)
			if err != nil || paidOrders != 1 || len(requests) != 2 {
				t.Fatalf("recovery did not leave one paid order without a third POST: %d, %d, %v", paidOrders, len(requests), err)
			}
		})
	})
}

func stripeDurabilitySignature(at time.Time, body []byte) string {
	h := hmac.New(sha256.New, []byte(stripeDurabilitySecret))
	fmt.Fprintf(h, "%d.", at.Unix())
	h.Write(body)
	return fmt.Sprintf("t=%d,v1=%x", at.Unix(), h.Sum(nil))
}
