// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLStarsWebhookLifecycle(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, raw *sql.DB, dialect database.Dialect) {
		db := database.NewPlatformDB(raw)
		svc := billing.NewService(db, dialect)
		payments := billing.NewPaymentRouter(svc)
		const token = "123:test"
		const secret = "fixture-stars-webhook"
		const support = "For payment help, contact Sakura-Bot support."
		var invoices, replies, historyReads atomic.Int32
		answers := make(chan bool, 12)
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/bot123:test/createInvoiceLink":
				var body struct {
					Payload       string
					Currency      string
					ProviderToken string `json:"provider_token"`
					Prices        []struct{ Amount int64 }
				}
				if json.NewDecoder(req.Body).Decode(&body) != nil || !billing.OwnStarsInvoice(body.Payload) ||
					body.Currency != "XTR" || body.ProviderToken != "" || len(body.Prices) != 1 ||
					(body.Prices[0].Amount != 600 && body.Prices[0].Amount != 6000) {
					t.Error("unexpected Stars invoice")
					http.Error(w, "invalid invoice", http.StatusBadRequest)
					return
				}
				fmt.Fprintf(w, `{"ok":true,"result":"https://t.me/$fixture-%d"}`, invoices.Add(1))
			case "/bot123:test/answerPreCheckoutQuery":
				var body struct {
					ID string `json:"pre_checkout_query_id"`
					OK bool
				}
				if json.NewDecoder(req.Body).Decode(&body) != nil || body.ID == "" {
					t.Error("missing Telegram query identifier")
				}
				answers <- body.OK
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			case "/bot123:test/setWebhook":
				var body struct {
					Allowed []string `json:"allowed_updates"`
					Drop    bool     `json:"drop_pending_updates"`
				}
				if json.NewDecoder(req.Body).Decode(&body) != nil || body.Drop || !slices.Contains(body.Allowed, "pre_checkout_query") ||
					!slices.Contains(body.Allowed, "message") {
					t.Error("missing Stars updates or unsafe webhook registration")
				}
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			case "/bot123:test/sendMessage":
				var body struct{ Text string }
				if json.NewDecoder(req.Body).Decode(&body) != nil || body.Text != support {
					t.Error("incorrect /paysupport response")
				}
				replies.Add(1)
				fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
			case "/bot123:test/getStarTransactions":
				historyReads.Add(1)
				fmt.Fprint(w, `{"ok":true,"result":{"transactions":[]}}`)
			default:
				t.Errorf("unexpected Bot API request %s", req.URL.Path)
				http.NotFound(w, req)
			}
		}))
		defer api.Close()
		direct := tg.NewDirectBotAPI(tg.WithDirectBaseURL(api.URL))
		stars, err := billing.NewStarsCheckout(token, `{"pro":{"1":600,"12":6000}}`, support, "", direct)
		if err != nil {
			t.Fatal(err)
		}
		payments.Register(stars)
		env := filepath.Join(t.TempDir(), ".env")
		if err = os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN="+token+"\nTELEGRAM_WEBHOOK_SECRET="+secret+
			"\nTELEGRAM_WEBHOOK_PUBLIC_URL=https://fixture.test/webhooks/telegram/bot/main\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runtime, err := NewMain(config.New(env, ""), db, dialect, direct, nil)
		if err != nil || runtime == nil {
			t.Fatalf("main intake: %v", err)
		}
		runtime.UseStarsPayments(payments)
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID})
		if err := runtime.register(ctx); err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.Handle("POST /webhooks/telegram/bot/{account_id}", runtime.Handler)
		deliver := func(update string, header string) int {
			req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(update)).WithContext(ctx)
			req.Header.Set(botapi.HeaderSecretToken, header)
			out := httptest.NewRecorder()
			mux.ServeHTTP(out, req)
			return out.Code
		}
		assertDelivery := func(update string, want int) {
			t.Helper()
			if status := deliver(update, secret); status != want {
				t.Fatalf("webhook status %d, want %d", status, want)
			}
		}
		pre := func(update, buyer int, query, invoice string, stars int64) string {
			return fmt.Sprintf(`{"update_id":%d,"pre_checkout_query":{"id":%q,"from":{"id":%d},"currency":"XTR","total_amount":%d,"invoice_payload":%q}}`,
				update, query, buyer, stars, invoice)
		}
		receipt := func(update, buyer int, field string, invoice string, stars int64, charge string) string {
			return fmt.Sprintf(`{"update_id":%d,"message":{"chat":{"id":%d,"type":"private"},"%s":{"currency":"XTR","total_amount":%d,"invoice_payload":%q,"telegram_payment_charge_id":%q}}}`,
				update, buyer, field, stars, invoice, charge)
		}
		order, err := payments.CreateStarsPlanCheckout(ctx, "stars-month-attempt-1", "pro", 1, 990, 600)
		if err != nil {
			t.Fatal(err)
		}
		if replay, err := payments.CreateStarsPlanCheckout(ctx, "stars-month-attempt-1", "pro", 1, 990, 600); err != nil || *order != *replay || invoices.Load() != 1 {
			t.Fatalf("invoice retry: %+v %v", replay, err)
		}
		if deliver(pre(1, 101, "without-secret", order.ExternalID, 600), "") != http.StatusUnauthorized || len(answers) != 0 {
			t.Fatal("unauthenticated payment callback reached the Bot API")
		}
		assertDelivery(pre(2, 101, "wrong-amount", order.ExternalID, 601), http.StatusOK)
		if <-answers {
			t.Fatal("wrong amount was authorized")
		}
		// The database must select one payer even when both updates arrive concurrently.
		statuses := make(chan int, 2)
		go func() { statuses <- deliver(pre(3, 101, "query-one", order.ExternalID, 600), secret) }()
		go func() { statuses <- deliver(pre(4, 202, "query-two", order.ExternalID, 600), secret) }()
		for range 2 {
			if status := <-statuses; status != http.StatusOK {
				t.Fatalf("concurrent pre-checkout: %d", status)
			}
		}
		if a, b := <-answers, <-answers; a == b {
			t.Fatal("expected exactly one authorized payer")
		}
		var buyer int
		if err := raw.QueryRow(`SELECT payer_id FROM billing_stars_checkouts WHERE tenant_id=? AND order_id=?`, tenant.DefaultTenantID, order.ID).Scan(&buyer); err != nil {
			t.Fatal(err)
		}
		assertDelivery(receipt(5, 999, "successful_payment", order.ExternalID, 600, "stars-charge-1"), http.StatusServiceUnavailable)
		paid := receipt(6, buyer, "successful_payment", order.ExternalID, 600, "stars-charge-1")
		assertDelivery(paid, http.StatusOK)
		assertDelivery(paid, http.StatusOK)
		refund := receipt(7, buyer, "refunded_payment", order.ExternalID, 600, "stars-charge-1")
		assertDelivery(refund, http.StatusOK)
		assertDelivery(refund, http.StatusOK)

		annual, err := payments.CreateStarsPlanCheckout(ctx, "stars-year-attempt-2", "pro", 12, 11880, 6000)
		if err != nil {
			t.Fatal(err)
		}
		assertDelivery(`{"update_id":8,"message":{"chat":{"id":303,"type":"private"},"from":{"id":303},"text":"/paysupport"}}`, http.StatusOK)
		if processed, err := runtime.ProcessOne(ctx); !processed || err != nil || replies.Load() != 1 {
			t.Fatalf("payment support reply: %t %v", processed, err)
		}

		// After an operator removes pricing, the same Bot still owes receipts
		// and reconciliation for invoice URLs it already issued.
		receiver, err := billing.NewStarsReceiptReceiver(token, support, "", direct)
		if err != nil {
			t.Fatal(err)
		}
		payments = billing.NewPaymentRouter(svc)
		payments.Register(receiver)
		if len(payments.StarsPrices()) != 0 || !payments.HasStarsReceiver(123) || payments.HasStarsReceiver(124) {
			t.Fatal("receipt-only Stars readiness does not match the current Bot")
		}
		if _, err := payments.CreateStarsPlanCheckout(ctx, "stars-disabled-attempt", "pro", 1, 990, 600); !errors.Is(err, billing.ErrUnknownPaymentProvider) || invoices.Load() != 2 {
			t.Fatalf("disabled Stars created a new invoice: %v", err)
		}
		runtime, err = NewMain(config.New(env, ""), db, dialect, direct, nil)
		if err != nil || runtime == nil {
			t.Fatalf("restarted main intake: %v", err)
		}
		runtime.UseStarsPayments(payments)
		if err := runtime.register(ctx); err != nil {
			t.Fatal(err)
		}
		mux = http.NewServeMux()
		mux.Handle("POST /webhooks/telegram/bot/{account_id}", runtime.Handler)
		assertDelivery(pre(9, 303, "second-query", annual.ExternalID, 6000), http.StatusOK)
		select {
		case approved := <-answers:
			if !approved {
				t.Fatal("previously issued annual checkout was denied")
			}
		default:
			t.Fatal("previously issued annual checkout received no answer")
		}
		assertDelivery(receipt(10, 303, "refunded_payment", annual.ExternalID, 6000, "stars-charge-2"), http.StatusOK)
		assertDelivery(receipt(11, 303, "successful_payment", annual.ExternalID, 6000, "stars-charge-2"), http.StatusOK)
		assertDelivery(receipt(11, 303, "successful_payment", annual.ExternalID, 6000, "stars-charge-2"), http.StatusOK)
		assertDelivery(`{"update_id":12,"message":{"chat":{"id":303,"type":"private"},"from":{"id":303},"text":"/paysupport"}}`, http.StatusOK)
		if processed, err := runtime.ProcessOne(ctx); !processed || err != nil || replies.Load() != 2 {
			t.Fatalf("payment support with pricing disabled: %t %d %v", processed, replies.Load(), err)
		}
		if err := payments.ProcessRecurring(ctx); err != nil || historyReads.Load() != 1 {
			t.Fatalf("Stars history was not checked with pricing disabled: %d %v", historyReads.Load(), err)
		}

		account, err := svc.GetAccount(ctx)
		if err != nil || account.AvailableBalanceMicros != 5_000_000 {
			t.Fatalf("duplicate or already refunded purchase granted benefits: %+v %v", account, err)
		}
		summary, err := payments.Summary(ctx)
		if err != nil || len(summary.Orders) != 2 {
			t.Fatalf("order history: %+v %v", summary.Orders, err)
		}
		for _, line := range summary.Orders {
			if line.Currency != "XTR" || line.Loss != line.Amount || line.State != "paid" ||
				(line.ID == order.ID && line.TermState != "review") || (line.ID == annual.ID && line.TermState != "ended") {
				t.Fatalf("Stars order history: %+v", line)
			}
		}
		today := time.Now().UTC().Format(time.DateOnly)
		report, err := svc.ReconcilePlatform(ctx, today, today)
		if err != nil || len(report.Adjustments) != 1 || report.Adjustments[0].Provider != "telegram_stars" ||
			report.Adjustments[0].Currency != "XTR" || report.Adjustments[0].Count != 2 {
			t.Fatalf("payment reconciliation: %+v %v", report, err)
		}
	})
}
