// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLStarsHistoryRecovery(t *testing.T) {
	withBillingMySQL(t, func(db *database.PlatformDB) {
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID})
		s := NewService(db, database.DialectMySQL)
		now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
		s.nowFn = func() time.Time { return now }
		var mu sync.Mutex
		var history []map[string]any
		failSecondPage := false
		var requested []int
		var invoiceCalls atomic.Int32
		lateInvoice := make(chan struct{})
		finishInvoice := make(chan struct{})
		releaseInvoice := sync.OnceFunc(func() { close(finishInvoice) })
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/bot123:test/createInvoiceLink":
				if invoiceCalls.Add(1) == 3 {
					close(lateInvoice)
					<-finishInvoice
				}
				fmt.Fprint(w, `{"ok":true,"result":"https://t.me/$fixture-history"}`)
			case "/bot123:test/answerPreCheckoutQuery":
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			case "/bot123:test/getStarTransactions":
				mu.Lock()
				defer mu.Unlock()
				var query struct{ Offset, Limit int }
				if err := json.NewDecoder(req.Body).Decode(&query); err != nil || query.Limit != 100 || query.Offset < 0 {
					http.Error(w, "bad history query", http.StatusBadRequest)
					return
				}
				requested = append(requested, query.Offset)
				if failSecondPage && query.Offset == 99 {
					failSecondPage = false
					http.Error(w, "temporary provider failure", http.StatusServiceUnavailable)
					return
				}
				start := min(query.Offset, len(history))
				end := min(start+query.Limit, len(history))
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"transactions": history[start:end]}})
			default:
				t.Errorf("unexpected external method %s", req.URL.Path)
				http.NotFound(w, req)
			}
		}))
		defer server.Close()
		defer releaseInvoice()
		p, err := NewStarsCheckout("123:test", `{"pro":{"1":600}}`, "Fixture support", "", tg.NewDirectBotAPI(tg.WithDirectBaseURL(server.URL)))
		if err != nil {
			t.Fatal(err)
		}
		router := func() *PaymentRouter {
			r := NewPaymentRouter(s)
			r.Register(p)
			return r
		}
		r := router()
		open := func(key, query string) *CheckoutOrder {
			t.Helper()
			order, err := r.CreateStarsPlanCheckout(ctx, key, "pro", 1, 990, 600)
			if err != nil {
				t.Fatal(err)
			}
			q := StarsPreCheckout{ID: query, InvoicePayload: order.ExternalID, Currency: "XTR", Total: 600}
			q.From.ID = 101
			if err := r.AnswerStarsPreCheckout(ctx, p.botID, q); err != nil {
				t.Fatal(err)
			}
			return order
		}
		first := open("stars-history-first", "history-pay-a")
		second := open("stars-history-second", "history-pay-b")
		foreign := func(id string, date int64) map[string]any {
			return map[string]any{"id": id, "date": date, "amount": 1, "source": map[string]any{"type": "fragment"}}
		}
		invoice := func(id, payload, direction string, amount, date int64) map[string]any {
			return map[string]any{"id": id, "date": date, "amount": amount, direction: map[string]any{
				"type": "user", "transaction_type": "invoice_payment", "invoice_payload": payload, "user": map[string]int64{"id": 101},
			}}
		}
		now = now.Add(5 * time.Minute)
		base := now.Unix()
		mu.Lock()
		history = []map[string]any{invoice("refunded-charge", "", "receiver", 600, base)}
		for i := 1; i < 100; i++ {
			history = append(history, foreign(fmt.Sprintf("foreign-%d", i), base-int64(i)))
		}
		history = append(history, invoice("refunded-charge", first.ExternalID, "source", 600, base-100))
		failSecondPage = true
		mu.Unlock()
		run := func() {
			t.Helper()
			if err := r.ProcessRecurring(ctx); err != nil {
				t.Fatal(err)
			}
		}
		position := func() int {
			t.Helper()
			var offset int
			if err := db.Raw().QueryRow("SELECT next_offset FROM billing_stars_history_cursors WHERE bot_id=?", p.botID).Scan(&offset); err != nil {
				t.Fatal(err)
			}
			return offset
		}
		run()
		if got := position(); got != 99 {
			t.Fatalf("page checkpoint %d", got)
		}
		r = router() // Resume with a separate router using only the persisted checkpoint.
		if err := r.ProcessRecurring(ctx); err == nil || position() != 99 {
			t.Fatalf("provider failure advanced the cursor: %v", err)
		}
		now = now.Add(31 * time.Second)
		mu.Lock()
		history = append([]map[string]any{foreign("shifted-head", base+1)}, history...)
		mu.Unlock()
		run()
		run()
		if got := position(); got != 0 {
			t.Fatalf("completed sweep did not clear its offset: %d", got)
		}
		journal := func(orderID, state string, micros int64) {
			t.Helper()
			var status, term string
			var loss int64
			if err := db.Raw().QueryRow(`SELECT o.status,c.term_state,c.refund_micros FROM payment_orders o
				JOIN billing_stars_checkouts c ON c.tenant_id=o.tenant_id AND c.order_id=o.id
				WHERE o.tenant_id=? AND o.id=?`, tenant.DefaultTenantID, orderID).Scan(&status, &term, &loss); err != nil || status != "paid" || term != state || loss != micros {
				t.Fatalf("native checkout journal: %s %s %d %v", status, term, loss, err)
			}
		}
		balance := func(want int64) {
			t.Helper()
			account, err := s.GetAccount(ctx)
			if err != nil || account.AvailableBalanceMicros != want {
				t.Fatalf("wallet balance: %+v %v", account, err)
			}
		}
		journal(first.ID, "ended", 600_000_000)
		balance(0)

		now = now.Add(time.Minute)
		mu.Lock()
		history = append([]map[string]any{invoice("missing-charge", second.ExternalID, "source", 601, base+2)}, history...)
		mu.Unlock()
		run()
		balance(0)
		reviews, err := r.Reviews(ctx)
		if err != nil || len(reviews) != 1 || reviews[0].Kind != "stars_history" || reviews[0].ID != second.ExternalID {
			t.Fatalf("amount mismatch did not reach review: %+v %v", reviews, err)
		}
		mu.Lock()
		history[0] = invoice("missing-charge", second.ExternalID, "source", 600, base+2)
		mu.Unlock()
		if err := r.RetryAdjustment(ctx, second.ExternalID); err != nil {
			t.Fatal(err)
		}
		for range 4 {
			run()
		}
		journal(second.ID, "", 0)
		balance(5_000_000)
		reviews, err = r.Reviews(ctx)
		if err != nil || len(reviews) != 0 {
			t.Fatalf("settlement did not clear review: %+v %v", reviews, err)
		}

		const coolingKey = "stars-invoice-during-cooling"
		finished := make(chan error, 1)
		go func() {
			order, err := r.CreateStarsPlanCheckout(ctx, coolingKey, "pro", 1, 990, 600)
			if order != nil {
				err = fmt.Errorf("checkout published during cooling: status=%q", order.Status)
			}
			finished <- err
		}()
		select {
		case <-lateInvoice:
		case <-time.After(5 * time.Second):
			t.Fatal("late invoice did not reach Telegram")
		}
		if _, err := db.Raw().ExecContext(ctx, `UPDATE tenants SET status='cooling' WHERE id=?`, tenant.DefaultTenantID); err != nil {
			t.Fatal(err)
		}
		releaseInvoice()
		if err := <-finished; !errors.Is(err, ErrCheckoutPending) {
			t.Fatalf("late invoice was not fenced: %v", err)
		}
		for _, key := range []string{"stars-history-first", "stars-cooling-new-order"} {
			if order, err := r.CreateStarsPlanCheckout(ctx, key, "pro", 1, 990, 600); order != nil || !errors.Is(err, ErrCheckoutPending) || invoiceCalls.Load() != 3 {
				t.Fatalf("invoice available during cooling: %v", err)
			}
		}
		var unstored int
		if err := db.Raw().QueryRowContext(ctx, `SELECT COUNT(*) FROM billing_stars_checkouts WHERE tenant_id=? AND checkout_url='' AND link_claim=''`, tenant.DefaultTenantID).Scan(&unstored); err != nil || unstored != 1 {
			t.Fatalf("late invoice was not discarded and its claim released: %d %v", unstored, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requested) < 5 || requested[0] != 0 || requested[1] != 99 || requested[2] != 99 {
			t.Fatalf("history pagination did not resume after retry: %v", requested)
		}
	})
}
