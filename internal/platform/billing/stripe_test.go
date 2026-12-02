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
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type stripeTransport func(*http.Request) (*http.Response, error)

func (f stripeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStripeCheckoutSettlement(t *testing.T) {
	pdb, svc := openBillingTestDB(t)
	if _, err := pdb.Raw().Exec("CREATE TABLE tenants(id TEXT PRIMARY KEY,status TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := pdb.Raw().Exec("INSERT INTO tenants VALUES(?,'active')", regressTenant); err != nil {
		t.Fatal(err)
	}
	p, err := NewStripeCheckout("sk_test", "whsec_test", "https://app.example/billing")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	p.now = func() time.Time { return now }
	p.httpClient.Transport = stripeTransport(func(r *http.Request) (*http.Response, error) {
		user, _, ok := r.BasicAuth()
		if !ok || user != "sk_test" || r.URL.Host != "api.stripe.com" || r.URL.Path != "/v1/checkout/sessions" || r.Header.Get("Idempotency-Key") == "" || r.FormValue("line_items[0][price_data][unit_amount]") != "500" || r.FormValue("metadata[sakura_product]") != "wallet" {
			t.Fatal("invalid upstream checkout request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"cs_test_normal","url":"https://checkout.stripe.com/c/pay/session"}`)), Header: http.Header{}}, nil
	})
	router := NewPaymentRouter(svc)
	router.Register(p)
	ctx := tenant.WithContext(context.Background(), tenant.Context{TenantID: regressTenant})
	quote, err := router.CreateCheckout(ctx, "stripe", "one-checkout-attempt", 500)
	if err != nil || quote.URL == "" || quote.ExternalID != "cs_test_normal" {
		t.Fatalf("quote=%+v err=%v", quote, err)
	}
	retry, err := router.CreateCheckout(ctx, "stripe", "one-checkout-attempt", 500)
	if err != nil || retry.ID != quote.ID {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	intentID := func(session string) string { return "pi_fixture_" + session }
	deliver := func(event, session, status string, cents int, at time.Time) (*PaymentProcessResult, error) {
		body := []byte(fmt.Sprintf(`{"type":"checkout.session.completed","id":%q,"data":{"object":{
			"id":%q,"mode":"payment","currency":"usd","payment_status":%q,"amount_total":%d,
			"payment_intent":%q,"metadata":{"sakura_product":"wallet"}
		}}}`, event, session, status, cents, intentID(session)))
		h := hmac.New(sha256.New, []byte("whsec_test"))
		fmt.Fprintf(h, "%d.", at.Unix())
		h.Write(body)
		return router.HandleWebhook(context.Background(), "stripe", body, fmt.Sprintf("t=%d,v1=bad,v1=%x", at.Unix(), h.Sum(nil)))
	}
	if _, err := deliver("evt_1", quote.ExternalID, "paid", 500, now.Add(-6*time.Minute)); !errors.Is(err, ErrInvalidPaymentSignature) {
		t.Fatal("expired signature", err)
	}
	if result, err := deliver("evt_1", quote.ExternalID, "unpaid", 500, now); err != nil || result != nil {
		t.Fatal("unpaid checkout", result, err)
	}
	if _, err := deliver("evt_1", quote.ExternalID, "paid", 501, now); !errors.Is(err, ErrPaymentOrderMismatch) {
		t.Fatal("wrong amount", err)
	}
	assertSettlement := func(wantStatus, wantEvent, wantIntent string, wantCredits, wantReceipts int) {
		t.Helper()
		var status, event, intent string
		var credits, receipts, notices int
		err := pdb.Raw().QueryRowContext(ctx, `SELECT o.status,o.external_event_id,
			COALESCE((SELECT intent_id FROM billing_stripe_links l WHERE l.tenant_id=o.tenant_id AND l.order_id=o.id),''),
			(SELECT COUNT(*) FROM usage_ledger l WHERE l.tenant_id=o.tenant_id AND l.reference_id=o.id AND l.entry_type=?),
			(SELECT COUNT(*) FROM payment_event_receipts e WHERE e.tenant_id=o.tenant_id AND e.order_id=o.id),
			(SELECT COUNT(*) FROM billing_notices n WHERE n.tenant_id=o.tenant_id AND n.reference_id=o.id AND n.kind='payment_received')
			FROM payment_orders o WHERE o.tenant_id=? AND o.id=?`, LedgerTypeTopUp, regressTenant, quote.ID).
			Scan(&status, &event, &intent, &credits, &receipts, &notices)
		if err != nil || status != wantStatus || event != wantEvent || intent != wantIntent ||
			credits != wantCredits || receipts != wantReceipts || notices != wantCredits {
			t.Fatalf("settlement state: status=%q event=%q intent=%q credits=%d receipts=%d notices=%d err=%v",
				status, event, intent, credits, receipts, notices, err)
		}
	}
	// Simulate a failure between the ledger write and the order transition.
	if _, err := pdb.Raw().Exec(`CREATE TRIGGER checkout_busy BEFORE UPDATE ON payment_orders BEGIN SELECT RAISE(ABORT,'busy'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := deliver("evt_1", quote.ExternalID, "paid", 500, now); err == nil {
		t.Fatal("failed transition acknowledged")
	}
	acc, err := svc.GetAccount(ctx)
	if err != nil || acc.AvailableBalanceMicros != 0 {
		t.Fatal("partial credit", acc, err)
	}
	assertSettlement("pending", "", "", 0, 0)
	if _, err := pdb.Raw().Exec("DROP TRIGGER checkout_busy"); err != nil {
		t.Fatal(err)
	}
	// An unavailable PaymentIntent link must roll back the whole settlement.
	if _, err := pdb.Raw().Exec(`CREATE TRIGGER stripe_link_busy BEFORE INSERT ON billing_stripe_links
		BEGIN SELECT RAISE(ABORT,'stripe intent unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := deliver("evt_1", quote.ExternalID, "paid", 500, now); err == nil || !strings.Contains(err.Error(), "stripe intent unavailable") {
		t.Fatalf("PaymentIntent write failure was not surfaced: %v", err)
	}
	assertSettlement("pending", "", "", 0, 0)
	acc, err = svc.GetAccount(ctx)
	if err != nil || acc.AvailableBalanceMicros != 0 {
		t.Fatal("PaymentIntent failure left a wallet credit", acc, err)
	}
	if _, err := pdb.Raw().Exec("DROP TRIGGER stripe_link_busy"); err != nil {
		t.Fatal(err)
	}
	first, err := deliver("evt_1", quote.ExternalID, "paid", 500, now)
	if err != nil || first == nil || first.OrderID != quote.ID || first.AlreadyProcessed || first.BalanceAfterMicros != 5_000_000 {
		t.Fatalf("paid: %+v %v", first, err)
	}
	assertSettlement("paid", "evt_1", intentID(quote.ExternalID), 1, 1)
	for _, event := range []string{"evt_1", "evt_new"} {
		replay, err := deliver(event, quote.ExternalID, "paid", 500, now)
		if err != nil || replay == nil || !replay.AlreadyProcessed || replay.BalanceAfterMicros != first.BalanceAfterMicros {
			t.Fatalf("replay: %+v %v", replay, err)
		}
	}
	assertSettlement("paid", "evt_1", intentID(quote.ExternalID), 1, 2)
	other := tenant.WithContext(context.Background(), tenant.Context{TenantID: "0000000000007000800000000000000e"})
	if _, err := router.RecordOrder(other, "stripe", "cs_other", 5_000_000); err != nil {
		t.Fatal(err)
	}
	if _, err := deliver("evt_1", "cs_other", "paid", 500, now); !errors.Is(err, ErrPaymentOrderMismatch) {
		t.Fatal("shared event", err)
	}
}
