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
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLReconcileTenantRetirement(t *testing.T) {
	withBillingMySQL(t, func(db *database.PlatformDB) {
		ctx := t.Context()
		account, _, err := tenantstore.NewRepository(db).CreateTenant(ctx, "retirement-payment", "Retirement payments", "en-US", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		tid := account.ID
		owner := tenant.WithContext(ctx, tenant.Context{TenantID: tid})
		now := time.Now().UTC()
		const amount = 3_700_000
		states := map[string]string{
			"cs_test_retirement_paid":   `"status":"complete","payment_status":"paid","payment_intent":"pi_retirement_paid"`,
			"cs_test_retirement_closed": `"status":"expired","payment_status":"unpaid","payment_intent":null`,
			"cs_test_retirement_review": `"status":"complete","payment_status":"unpaid","payment_intent":null`,
		}
		calls := 0
		router := stripeCheckoutFixtureRouter(t, db, func() time.Time { return now }, func(req *http.Request) (*http.Response, error) {
			id := strings.TrimPrefix(req.URL.Path, "/v1/checkout/sessions/")
			state, ok := states[id]
			if !ok || req.Method != http.MethodGet {
				t.Errorf("unexpected payment retirement request: %s %s", req.Method, req.URL.Path)
				return nil, errors.New("unexpected request")
			}
			calls++
			body := fmt.Sprintf(`{"id":%q,"mode":"payment","amount_total":370,"currency":"usd",%s}`, id, state)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		ids := map[string]string{}
		for external := range states {
			var plan *planQuote
			if external == "cs_test_retirement_closed" {
				plan = &planQuote{Code: "pro", Months: 1, Grant: 500_000, Grace: 7}
			}
			id, err := router.recordQuote(owner, PaymentProviderStripe, external, amount, plan)
			if err != nil {
				t.Fatal(err)
			}
			ids[external] = id
		}
		if err := router.ReconcileTenantRetirement(ctx, tid); err == nil || calls != 0 {
			t.Fatalf("active tenant triggered retirement requests: %d, %v", calls, err)
		}
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := db.Raw().ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`UPDATE tenants SET status='cooling' WHERE id=?`, tid)
		receipt := database.NewUUIDv7Hex()
		exec(`INSERT INTO tenant_erasure_jobs(tenant_id,receipt,phase,requested_at,deadline,due_at,object_backend,vector_backend)
			VALUES(?,?,'cooling',?,?,?,'','')`, tid, receipt, now.Unix()-3600, now.Unix(), now.Unix())
		if err := router.ReconcileTenantRetirement(ctx, tid); err != nil {
			t.Fatal(err)
		}
		orderState := func(external string) (string, int64) {
			t.Helper()
			var status string
			var closed int64
			err := db.Raw().QueryRowContext(ctx, `SELECT status,retirement_closed_at FROM payment_orders
				WHERE tenant_id=? AND id=?`, tid, ids[external]).Scan(&status, &closed)
			if err != nil {
				t.Fatal(err)
			}
			return status, closed
		}
		if status, closed := orderState("cs_test_retirement_paid"); status != "paid" || closed != 0 {
			t.Fatalf("verified payment was not credited: %s, %d", status, closed)
		}
		if _, closed := orderState("cs_test_retirement_closed"); closed == 0 {
			t.Fatal("authoritatively expired payment is still open")
		}
		reviews, err := router.retirementReviews(ctx)
		id := "retire-order-" + ids["cs_test_retirement_review"]
		if err != nil || len(reviews) != 1 || reviews[0].ID != id {
			t.Fatalf("unverified checkout was not the only review: %+v, %v", reviews, err)
		}
		if err = router.ConfirmPaymentRetirement(ctx, id, "operator-fixture", "case reviewed at payment provider"); err != nil {
			t.Fatal(err)
		}
		var digest string
		err = db.Raw().QueryRowContext(ctx, `SELECT record_ref FROM erased_financial_records WHERE receipt=? AND category='checkout_review'`, receipt).Scan(&digest)
		if err != nil || len(digest) != 64 {
			t.Fatalf("operator evidence digest missing: %v", err)
		}
		if reviews, err := router.retirementReviews(ctx); err != nil || len(reviews) != 0 {
			t.Fatalf("confirmed payment still in retirement review: %+v, %v", reviews, err)
		}
		deliver := func(kind, event, external, intent, product string, cents int) (*PaymentProcessResult, error) {
			t.Helper()
			paymentStatus := "paid"
			if kind == "checkout.session.expired" {
				paymentStatus = "unpaid"
			}
			body := []byte(fmt.Sprintf(`{"type":%q,"id":%q,"data":{"object":{
				"id":%q,"mode":"payment","currency":"usd","payment_status":%q,"amount_total":%d,
				"payment_intent":%q,"metadata":{"sakura_product":%q}
			}}}`, kind, event, external, paymentStatus, cents, intent, product))
			return router.HandleStripeWebhook(ctx, body, stripeDurabilitySignature(now, body), true)
		}
		paid, err := deliver("checkout.session.completed", "evt_retirement_paid", "cs_test_retirement_paid", "pi_retirement_paid", "wallet", 370)
		if err != nil || paid == nil || paid.ReviewRequired || !paid.AlreadyProcessed || paid.BalanceAfterMicros != amount {
			t.Fatalf("settled open order did not preserve payment replay: %+v, %v", paid, err)
		}
		if _, err := deliver("checkout.session.expired", "evt_retirement_expired", "cs_test_retirement_review", "", "wallet", 370); err != nil {
			t.Fatalf("expiry event for the manually closed order: %v", err)
		}
		for _, late := range []struct{ external, intent, product, status string }{
			{"cs_test_retirement_review", "pi_retirement_review", "wallet", "failed"},
			{"cs_test_retirement_closed", "pi_retirement_closed", "subscription_term", "pending"},
		} {
			if _, err := deliver("checkout.session.completed", "evt_wrong_amount", late.external, late.intent, late.product, 371); !errors.Is(err, ErrPaymentOrderMismatch) {
				t.Fatalf("invalid quote for closed order was accepted: %v", err)
			}
			for i, kind := range []string{"checkout.session.completed", "checkout.session.completed", "checkout.session.async_payment_succeeded"} {
				event := "evt_late_" + late.product
				if i == 2 {
					event += "_second"
				}
				result, err := deliver(kind, event, late.external, late.intent, late.product, 370)
				if err != nil || result == nil || result.OrderID != ids[late.external] || !result.ReviewRequired || result.BalanceAfterMicros != amount {
					t.Fatalf("closed payment was not retained for review: %+v, %v", result, err)
				}
			}
			if status, closed := orderState(late.external); status != late.status || closed == 0 {
				t.Fatalf("late callback changed the closed order: %s, %d", status, closed)
			}
		}
		var retained int
		if err := db.Raw().QueryRowContext(ctx, `SELECT COUNT(*) FROM erased_financial_records
			WHERE receipt=? AND category='checkout_review' AND event_type='late_payment_review'
			AND provider='stripe' AND currency='USD' AND amount_micros=? AND balance_micros=0`, receipt, amount).Scan(&retained); err != nil || retained != 2 {
			t.Fatalf("expected one retained event per closed order: %d, %v", retained, err)
		}
		for _, table := range []string{"payment_event_receipts", "billing_stripe_links"} {
			var count int
			if err := db.Raw().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE tenant_id=? AND order_id IN (?,?)`,
				tid, ids["cs_test_retirement_review"], ids["cs_test_retirement_closed"]).Scan(&count); err != nil || count != 0 {
				t.Fatalf("closed payment was recorded in %s: %d, %v", table, count, err)
			}
		}
		var startsAt, grants int64
		if err := db.Raw().QueryRowContext(ctx, `SELECT starts_at,grants_posted FROM billing_plan_purchases WHERE tenant_id=? AND order_id=?`,
			tid, ids["cs_test_retirement_closed"]).Scan(&startsAt, &grants); err != nil || startsAt != 0 || grants != 0 {
			t.Fatalf("closed payment activated the plan or posted credits: %d, %d, %v", startsAt, grants, err)
		}
		balance, err := router.billing.GetAccount(owner)
		if err != nil || balance.AvailableBalanceMicros != amount {
			t.Fatalf("unexpected reconciled wallet: %+v, %v", balance, err)
		}
	})
}
