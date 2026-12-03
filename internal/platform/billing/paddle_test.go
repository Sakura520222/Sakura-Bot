// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func paddleTestSignature(secret string, now time.Time, body []byte) string {
	ts := strconv.FormatInt(now.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(mac, "%s:%s", ts, body)
	return "ts=" + ts + ";h1=" + hex.EncodeToString(mac.Sum(nil))
}

func TestMySQLPaddleCheckout(t *testing.T) {
	withBillingMySQL(t, func(db *database.PlatformDB) {
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID})
		service := NewService(db, database.DialectMySQL)
		router := NewPaymentRouter(service)
		const link = "https://merchant.invalid/pay"
		const product = "pro_00000000000000000000000001"
		cfg := PaddleConfig{APIKey: "sandbox-fixture", WebhookSecret: "fixture-webhook", ProductID: product, CheckoutURL: link, Environment: "sandbox", RelaySecret: "fixture-relay"}
		p, err := NewPaddleCheckout(cfg)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
		p.now = func() time.Time { return now }
		router.Register(p)
		if !router.PaddleCheckoutEnabled() {
			t.Fatal("Paddle capability missing")
		}
		transactionID := func(sequence int32) string { return fmt.Sprintf("txn_%026d", sequence) }
		target := func(id string) string { return link + "?_ptxn=" + id }
		var calls atomic.Int32
		type created struct {
			id, claim string
		}
		createdByAPI := make(chan created, 4)
		release := make(chan struct{})
		releaseFirst := sync.OnceFunc(func() { close(release) })
		finishLate := make(chan struct{})
		releaseLate := sync.OnceFunc(func() { close(finishLate) })
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var body struct {
				Collection string `json:"collection_mode"`
				Currency   string `json:"currency_code"`
				Checkout   struct{ URL string }
				CustomData map[string]string `json:"custom_data"`
				Items      []struct {
					Quantity int
					Price    struct {
						Product string            `json:"product_id"`
						Tax     string            `json:"tax_mode"`
						Unit    map[string]string `json:"unit_price"`
					}
				}
			}
			if json.NewDecoder(req.Body).Decode(&body) != nil || req.URL.Path != "/transactions" ||
				req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer sandbox-fixture" ||
				body.Currency != "USD" || body.Collection != "automatic" || body.Checkout.URL != link || len(body.Items) != 1 ||
				body.Items[0].Quantity != 1 || body.Items[0].Price.Product != product || body.Items[0].Price.Tax != "internal" ||
				body.Items[0].Price.Unit["amount"] != "990" || !paddleCheckoutClaim.MatchString(body.CustomData["sakura_checkout"]) {
				t.Error("unexpected Paddle transaction request")
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			call := calls.Add(1)
			id := transactionID(call)
			createdByAPI <- created{id, body.CustomData["sakura_checkout"]}
			if call == 1 {
				<-release
				fmt.Fprintf(w, `{"data":{"id":%q,"status":"draft","currency_code":"USD","checkout":{"url":%q}}}`, id, target(id))
				return
			}
			if call == 3 {
				<-finishLate
				fmt.Fprintf(w, `{"data":{"id":%q,"status":"draft","currency_code":"USD","checkout":{"url":%q}}}`, id, target(id))
				return
			}
			http.Error(w, "response lost after creation", http.StatusBadGateway)
		}))
		defer upstream.Close()
		defer releaseFirst()
		defer releaseLate()
		p.apiOrigin = upstream.URL
		signed := func(body []byte, delta time.Duration) string {
			return paddleTestSignature(cfg.WebhookSecret, now.Add(delta), body)
		}
		event := func(kind, status, grand string, sequence int, tx created) []byte {
			return []byte(fmt.Sprintf(`{"event_id":%q,"event_type":%q,"data":{"id":%q,"status":%q,"currency_code":"USD","checkout":{"url":%q},"custom_data":{"sakura_checkout":%q},"details":{"totals":{"grand_total":%q,"balance":"0"}}}}`,
				fmt.Sprintf("evt_%026d", sequence), kind, tx.id, status, target(tx.id), tx.claim, grand))
		}
		receive := func() created {
			t.Helper()
			select {
			case v := <-createdByAPI:
				return v
			case <-time.After(5 * time.Second):
				t.Fatal("no Paddle transaction was created")
				return created{}
			}
		}
		type outcome struct {
			order *CheckoutOrder
			err   error
		}
		const firstKey = "paddle-first-order-attempt"
		const uncertainKey = "paddle-uncertain-order"
		complete := make(chan outcome, 1)
		go func() {
			order, err := router.CreatePlanCheckout(ctx, p.Name(), firstKey, "pro", 1, 990)
			complete <- outcome{order: order, err: err}
		}()
		first := receive()
		if _, err := router.CreatePlanCheckout(ctx, p.Name(), firstKey, "pro", 1, 990); !errors.Is(err, ErrCheckoutPending) || calls.Load() != 1 {
			t.Fatalf("concurrent request did not reuse its checkout reservation: %v", err)
		}
		releaseFirst()
		got := <-complete
		if got.err != nil || got.order == nil || got.order.ExternalID != first.id || got.order.URL != target(first.id) {
			t.Fatalf("native checkout: %+v %v", got.order, got.err)
		}
		if order, err := router.CreatePlanCheckout(ctx, p.Name(), firstKey, "pro", 1, 990); err != nil || *order != *got.order || calls.Load() != 1 {
			t.Fatalf("checkout retry: %+v %v", order, err)
		}
		if _, err := router.CreatePlanCheckout(ctx, p.Name(), firstKey, "pro", 12, 11880); !errors.Is(err, ErrPaymentOrderMismatch) {
			t.Fatalf("changed checkout quote accepted: %v", err)
		}
		if _, err := router.CreatePlanCheckout(ctx, p.Name(), uncertainKey, "pro", 1, 990); !errors.Is(err, ErrCheckoutPending) {
			t.Fatalf("lost provider response did not retain the reservation: %v", err)
		}
		second := receive()
		if _, err := router.CreatePlanCheckout(ctx, p.Name(), uncertainKey, "pro", 1, 990); !errors.Is(err, ErrCheckoutPending) || calls.Load() != 2 {
			t.Fatalf("uncertain checkout was sent twice: %v", err)
		}
		createdEvent := event("transaction.created", "draft", "990", 1, second)
		if _, err := router.HandleWebhook(ctx, p.Name(), createdEvent, signed(createdEvent, -10*time.Second)); !errors.Is(err, ErrInvalidPaymentSignature) {
			t.Fatalf("stale Paddle signature accepted: %v", err)
		}
		if _, err := router.HandleWebhook(ctx, p.Name(), append(createdEvent, ' '), signed(createdEvent, 0)); !errors.Is(err, ErrInvalidPaymentSignature) {
			t.Fatalf("modified callback accepted: %v", err)
		}
		if res, err := router.HandleWebhook(ctx, p.Name(), createdEvent, signed(createdEvent, 0)); err != nil || res != nil {
			t.Fatalf("signed creation did not recover checkout: %+v %v", res, err)
		}
		order, err := router.CreatePlanCheckout(ctx, p.Name(), uncertainKey, "pro", 1, 990)
		if err != nil || order.ExternalID != second.id || calls.Load() != 2 {
			t.Fatalf("recovered checkout: %+v %v", order, err)
		}
		relay := []byte(fmt.Sprintf(`{"external_order_id":%q,"external_event_id":"relay-fixture","amount_micros":9900000,"currency":"USD"}`, second.id))
		if _, err := router.HandleWebhook(ctx, p.Name(), relay, p.relay.ComputeSignature(relay)); !errors.Is(err, ErrInvalidPaymentSignature) {
			t.Fatalf("relay accepted a native transaction ID: %v", err)
		}
		wrong := event("transaction.completed", "completed", "100", 2, second)
		if _, err := router.HandleWebhook(ctx, p.Name(), wrong, signed(wrong, 0)); !errors.Is(err, ErrPaymentOrderMismatch) {
			t.Fatalf("invalid price settled: %v", err)
		}
		paid := event("transaction.completed", "completed", "990", 3, second)
		for i := range 2 {
			res, err := router.HandleWebhook(ctx, p.Name(), paid, signed(paid, 0))
			if err != nil || res == nil || res.OrderID != order.ID || res.AlreadyProcessed != (i == 1) || res.BalanceAfterMicros != 5_000_000 {
				t.Fatalf("payment %d: %+v %v", i, res, err)
			}
		}
		sub, err := service.GetSubscription(ctx)
		if err != nil || sub.PlanCode != "pro" || sub.CurrentPeriodEnd == nil {
			t.Fatalf("prepaid term was not activated: %+v %v", sub, err)
		}

		const lateKey = "paddle-checkout-during-cooling"
		go func() {
			order, err := router.CreatePlanCheckout(ctx, p.Name(), lateKey, "pro", 1, 990)
			complete <- outcome{order: order, err: err}
		}()
		late := receive()
		if _, err := db.Raw().ExecContext(ctx, `UPDATE tenants SET status='cooling' WHERE id=?`, tenant.DefaultTenantID); err != nil {
			t.Fatal(err)
		}
		releaseLate()
		got = <-complete
		if !errors.Is(got.err, ErrCheckoutPending) || got.order != nil {
			t.Fatalf("in-flight checkout released a link after cooling: %+v %v", got.order, got.err)
		}
		if got, err := router.CreatePlanCheckout(ctx, p.Name(), "paddle-cooling-new-order", "pro", 1, 990); !errors.Is(err, ErrCheckoutPending) || got != nil || calls.Load() != 3 {
			t.Fatalf("new checkout during cooling: %+v %v", got, err)
		}
		latePaid := event("transaction.completed", "completed", "990", 4, late)
		res, err := router.HandleWebhook(ctx, p.Name(), latePaid, signed(latePaid, 0))
		if err != nil || res == nil || res.AlreadyProcessed {
			t.Fatalf("late signed payment during cooling: %+v %v", res, err)
		}
		if got, err := router.CreatePlanCheckout(ctx, p.Name(), lateKey, "pro", 1, 990); err != nil || got == nil || got.ID != res.OrderID || got.Status != "paid" || got.URL != "" || calls.Load() != 3 {
			t.Fatalf("paid checkout retry returned an active link: %+v %v", got, err)
		}
	})
}
