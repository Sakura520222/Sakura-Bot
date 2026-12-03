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
			id, err := router.RecordOrder(owner, PaymentProviderStripe, external, amount)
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
		balance, err := router.billing.GetAccount(owner)
		if err != nil || balance.AvailableBalanceMicros != amount {
			t.Fatalf("unexpected reconciled wallet: %+v, %v", balance, err)
		}
	})
}
