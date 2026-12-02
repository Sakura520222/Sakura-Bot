package billing

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

type mockStripe struct {
	t             *testing.T
	mu            sync.Mutex
	setup         map[string]string
	intents       map[string]stripeIntent
	adjustments   map[string]any
	list          []map[string]any
	confirmations int
	mode          string
}

func (m *mockStripe) round(req *http.Request) (*http.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.URL.Host != "api.stripe.com" {
		return nil, errors.New("unexpected host")
	}
	user, _, ok := req.BasicAuth()
	if !ok || user != "sk_fixture" {
		m.t.Fatal("missing fixture credentials")
	}
	req.ParseForm()
	f := req.Form
	path := strings.TrimPrefix(req.URL.Path, "/v1/")
	var value any
	reply := func(v any) (*http.Response, error) {
		raw, _ := json.Marshal(v)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header)}, nil
	}
	switch {
	case path == "customers":
		id := f.Get("metadata[sakura_consent]")
		value = map[string]string{"id": "cus_" + id}
	case path == "checkout/sessions" && req.Method == "POST":
		id := f.Get("metadata[sakura_consent]")
		if f.Get("mode") != "setup" || f.Get("customer") != "cus_"+id || f.Get("payment_method_types[]") != "card" || !strings.Contains(f.Get("custom_text[submit][message]"), "UTC month") {
			m.t.Error("setup terms or ownership absent")
		}
		sid := "cs_setup_" + id
		m.setup[sid] = id
		value = map[string]string{"id": sid, "url": "https://checkout.stripe.com/c/pay/" + sid}
	case strings.HasPrefix(path, "checkout/sessions/"):
		sid := strings.TrimPrefix(path, "checkout/sessions/")
		id := m.setup[sid]
		value = map[string]any{"id": sid, "mode": "setup", "status": "complete", "customer": "cus_" + id, "metadata": map[string]string{"sakura_consent": id},
			"setup_intent": map[string]any{"id": "seti_" + id, "customer": "cus_" + id, "usage": "off_session", "status": "succeeded", "payment_method": "pm_" + id, "metadata": map[string]string{"sakura_consent": id}}}
	case path == "checkout/sessions" && req.Method == "GET":
		value = map[string]any{"data": m.list}
	case path == "payment_intents" && req.Method == "POST":
		order := f.Get("metadata[sakura_order]")
		if f.Get("confirm") != "" || req.Header.Get("Idempotency-Key") != "sakura-new-"+order {
			m.t.Error("unsafe fund confirmation")
		}
		var cents int64
		fmt.Sscan(f.Get("amount"), &cents)
		id := "pi_" + order
		pi := stripeIntent{ID: id, Status: "requires_confirmation", Amount: cents, Currency: "usd", Customer: stripeRef(f.Get("customer")), Method: stripeRef(f.Get("payment_method")), Metadata: map[string]string{"sakura_product": "auto_topup", "sakura_order": order}}
		m.intents[id] = pi
		value = pi
	case strings.HasPrefix(path, "payment_intents/"):
		parts := strings.Split(path, "/")
		pi, ok := m.intents[parts[1]]
		if !ok {
			m.t.Errorf("unknown PI")
			return reply(map[string]string{})
		}
		if len(parts) == 3 {
			switch parts[2] {
			case "confirm":
				if pi.Status != "requires_confirmation" || req.Header.Get("Idempotency-Key") != "sakura-confirm-"+pi.Metadata["sakura_order"] || f.Get("off_session") != "true" {
					m.t.Error("double or interactive confirm")
				}
				m.confirmations++
				switch m.mode {
				case "sca":
					pi.Status = "requires_payment_method"
					pi.LastError.Code = "authentication_required"
				case "decline":
					pi.Status = "requires_payment_method"
				default:
					pi.Status = "succeeded"
					pi.Received = pi.Amount
				}
				m.intents[pi.ID] = pi
				if m.mode == "lost" {
					return nil, errors.New("fixture lost confirmation response")
				}
			case "cancel":
				pi.Status = "canceled"
				m.intents[pi.ID] = pi
			default:
				m.t.Fatalf("unexpected payment command")
			}
		}
		value = pi
	case strings.HasPrefix(path, "refunds/") || strings.HasPrefix(path, "disputes/"):
		value = m.adjustments[strings.Split(path, "/")[1]]
	default:
		m.t.Fatalf("unexpected Stripe fixture endpoint %s", path)
	}
	return reply(value)
}
func TestRecurringWalletSQLite(t *testing.T) {
	pdb, s := openBillingTestDB(t)
	tid, actor := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
	_, err := pdb.Raw().Exec(`CREATE TABLE tenants(id TEXT PRIMARY KEY,status TEXT);
		CREATE TABLE platform_users(id TEXT PRIMARY KEY,status TEXT);CREATE TABLE tenant_members(tenant_id TEXT,user_id TEXT,role TEXT,status TEXT,PRIMARY KEY(tenant_id,user_id));
		CREATE TABLE billing_plan_purchases(order_id TEXT PRIMARY KEY,tenant_id TEXT,plan_code TEXT,months INTEGER,monthly_grant_micros INTEGER,grace_days INTEGER,operator_id TEXT,starts_at INTEGER DEFAULT 0,ends_at INTEGER DEFAULT 0,next_grant_at INTEGER DEFAULT 0,grants_posted INTEGER DEFAULT 0);`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pdb.Raw().Exec(`INSERT INTO tenants(id,status) VALUES(?,'active')`, tid); err != nil {
		t.Fatal(err)
	}
	if _, err = pdb.Raw().Exec(`INSERT INTO platform_users(id,status) VALUES(?,'active')`, actor); err != nil {
		t.Fatal(err)
	}
	createWalletOwner(t, s, tid, actor)
}
func withBillingMySQL(t *testing.T, exercise func(*database.PlatformDB)) {
	t.Helper()
	withBillingMySQLMigration(t, 0, nil, exercise)
}

func withBillingMySQLMigration(t *testing.T, predecessor int, seed, exercise func(*database.PlatformDB)) {
	t.Helper()
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN not configured")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "sakura_recur_" + database.NewUUIDv7Hex()
	if _, err = admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, e := admin.Exec("DROP DATABASE " + name); e != nil {
			t.Error(e)
		}
	}()
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(8)
	pdb := database.NewPlatformDB(db)
	migrations := tenantstore.P0Migrations()
	apply := func(steps []database.Migration) *database.MigrationReport {
		t.Helper()
		runner, err := database.NewMigrationRunner(steps...)
		if err != nil {
			t.Fatal(err)
		}
		runner.LockName = name
		report, err := runner.Apply(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	if seed != nil {
		var prior []database.Migration
		for _, migration := range migrations {
			if migration.Version <= predecessor {
				prior = append(prior, migration)
			}
		}
		applied := apply(prior).Applied
		if len(applied) == 0 || applied[len(applied)-1] != predecessor || len(prior) == len(migrations) {
			t.Fatalf("fixture has no upgrade after predecessor V%d: %v", predecessor, applied)
		}
		seed(pdb)
		if upgraded := apply(migrations).Applied; len(upgraded) != len(migrations)-len(prior) {
			t.Fatalf("unexpected migrations applied after predecessor V%d: %v", predecessor, upgraded)
		}
		if repeated := apply(migrations).Applied; len(repeated) != 0 {
			t.Fatalf("migration replay reapplied versions: %v", repeated)
		}
	} else {
		apply(migrations)
	}
	exercise(pdb)
}

func TestMySQLRecurringWallet(t *testing.T) {
	withBillingMySQL(t, func(pdb *database.PlatformDB) {
		tt, _, err := tenantstore.NewRepository(pdb).CreateTenant(t.Context(), "wallet-fixture", "Wallet fixture", "en-US", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		actor := database.NewUUIDv7Hex()
		if _, err := pdb.Raw().Exec(`INSERT INTO platform_users(id,username,display_name) VALUES(?,?,'Wallet fixture')`, actor, actor); err != nil {
			t.Fatal(err)
		}
		createWalletOwner(t, NewService(pdb, database.DialectMySQL), tt.ID, actor)
	})
}
func createWalletOwner(t *testing.T, s *Service, tid, actor string) {
	t.Helper()
	if _, err := s.platform.Raw().Exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')`, tid, actor); err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tid, ActorID: actor})
	exerciseRecurring(t, s, ctx)
}
func exerciseRecurring(t *testing.T, s *Service, ctx context.Context) {
	t.Helper()
	tid, _ := tenant.RequireTenantID(ctx)
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	s.nowFn = func() time.Time { return now }
	p, err := NewStripeCheckout("sk_fixture", "whsec_fixture", "https://merchant.invalid/billing")
	if err != nil {
		t.Fatal(err)
	}
	p.now = s.nowFn
	m := &mockStripe{t: t, setup: map[string]string{}, intents: map[string]stripeIntent{}, adjustments: map[string]any{}, mode: "lost"}
	p.httpClient.Transport = stripeTransport(m.round)
	r := NewPaymentRouter(s)
	r.Register(p)
	event := func(id, kind string, obj any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"id": id, "type": kind, "data": map[string]any{"object": obj}})
		stamp := fmt.Sprint(now.Unix())
		mac := hmac.New(sha256.New, []byte("whsec_fixture"))
		mac.Write(append([]byte(stamp+"."), raw...))
		if _, err := r.HandleWebhook(ctx, "stripe", raw, fmt.Sprintf("t=%s,v1=%x", stamp, mac.Sum(nil))); err != nil {
			t.Fatal(kind, err)
		}
	}
	terms := AutoTerms{Terms: AutoTermsVersion, Threshold: 2000, Amount: 500, MonthlyCap: 1000, Agree: true}
	if _, err = s.EnsureAccount(ctx); err != nil {
		t.Fatal(err)
	}
	legacyOn := true
	if _, err = s.UpdateAccountSettings(ctx, AccountSettingsPatch{AutoTopUpEnabled: &legacyOn}); err != nil {
		t.Fatal(err)
	}
	if err = r.ProcessRecurring(ctx); err != nil || m.confirmations != 0 {
		t.Fatal("legacy flag caused a charge", err)
	}
	bad := terms
	bad.Agree = false
	if _, err = r.StartAuto(ctx, "fixture-setup-0001", bad); !errors.Is(err, ErrAutoConsent) {
		t.Fatal(err)
	}
	if _, err = r.StartAuto(tenant.WithContext(ctx, tenant.Context{TenantID: tid, ActorID: "other"}), "fixture-setup-0001", terms); !errors.Is(err, ErrAutoConsent) {
		t.Fatal(err)
	}
	bind := func(key string) CheckoutOrder {
		t.Helper()
		res, e := r.StartAuto(ctx, key, terms)
		if e != nil {
			t.Fatal(e)
		}
		event("evt_setup_"+res.ID, "checkout.session.completed", map[string]any{"id": res.ExternalID, "mode": "setup", "metadata": map[string]string{"sakura_product": "auto_topup_setup"}})
		return res
	}
	first := bind("fixture-setup-0001")
	race := func(fn func() error) {
		t.Helper()
		var wg sync.WaitGroup
		out := make(chan error, 6)
		for range cap(out) {
			wg.Add(1)
			go func() { defer wg.Done(); out <- fn() }()
		}
		wg.Wait()
		close(out)
		for e := range out {
			if e != nil {
				t.Fatal(e)
			}
		}
	}
	getOrder := func(day time.Time) string {
		t.Helper()
		var v string
		if e := s.platform.Raw().QueryRow(`SELECT order_id FROM billing_auto_charges WHERE tenant_id=? AND charge_day=?`, tid, day.Format(time.DateOnly)).Scan(&v); e != nil {
			t.Fatal(e)
		}
		return v
	}
	wallet := func() int64 {
		t.Helper()
		a, e := s.GetAccount(ctx)
		if e != nil {
			t.Fatal(e)
		}
		return a.AvailableBalanceMicros
	}
	for day := range 2 {
		race(func() error { return r.reserveAuto(ctx, first.ID) })
		order := getOrder(now)
		race(func() error { return r.processCharge(ctx, p, order) })
		race(func() error { return r.processCharge(ctx, p, order) })
		event(fmt.Sprintf("evt_paid_%d", day), "payment_intent.succeeded", map[string]any{"id": "pi_" + order, "metadata": map[string]string{"sakura_product": "auto_topup"}})
		if m.confirmations != day+1 || wallet() != int64(day+1)*5_000_000 {
			t.Fatal("duplicate payment", m.confirmations, wallet())
		}
		now = now.Add(24 * time.Hour)
	}
	if err = r.reserveAuto(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	var total int
	if e := s.platform.Raw().QueryRow(`SELECT COUNT(*) FROM billing_auto_charges WHERE tenant_id=?`, tid).Scan(&total); e != nil || total != 2 {
		t.Fatalf("monthly cap failed: %d %v", total, e)
	}
	order := getOrder(now.Add(-2 * 24 * time.Hour))
	pi := "pi_" + order
	adjust := func(id, kind, status string, amount int64, flows []int64, key string) {
		t.Helper()
		obj := map[string]any{"id": id, "status": status, "currency": "usd", "payment_intent": pi, "amount": amount}
		var tx []map[string]any
		for _, n := range flows {
			tx = append(tx, map[string]any{"amount": n, "currency": "usd"})
		}
		obj["balance_transactions"] = tx
		m.adjustments[id] = obj
		event("evt_"+key, kind, map[string]any{"id": id})
		race(func() error { return r.reconcileAdjustment(ctx, p, id) })
	}
	adjust("re_fixture", "refund.updated", "succeeded", 200, nil, "refund")
	if wallet() != 8_000_000 {
		t.Fatal(wallet())
	}
	adjust("re_fixture", "refund.created", "succeeded", 200, nil, "earlier")
	if wallet() != 8_000_000 {
		t.Fatal(wallet())
	}
	adjust("du_fixture", "charge.dispute.funds_withdrawn", "under_review", 500, []int64{-500}, "withdraw")
	if wallet() != 5_000_000 {
		t.Fatal("combined loss exceeds order", wallet())
	}
	adjust("du_fixture", "charge.dispute.funds_reinstated", "won", 500, []int64{-500, 500}, "won")
	if wallet() != 8_000_000 {
		t.Fatal(wallet())
	}
	adjust("re_fixture", "refund.failed", "failed", 200, nil, "failed")
	if wallet() != 10_000_000 {
		t.Fatal(wallet())
	}
	summary, e := r.Summary(ctx)
	if e != nil || summary.Unread == 0 || summary.Auto.State != "paused" {
		t.Fatal(summary, e)
	}
	if err = s.ReadNotices(ctx, []string{summary.Notices[0].ID}); err != nil {
		t.Fatal(err)
	}
	var csv bytes.Buffer
	if err = s.Export(ctx, &csv, now.Add(-72*time.Hour).Truncate(24*time.Hour), now.Truncate(24*time.Hour), "ledger"); err != nil || !strings.Contains(csv.String(), "dispute_credit") {
		t.Fatal(csv.String(), err)
	}
	now = time.Date(2030, 2, 1, 12, 0, 0, 0, time.UTC)
	second := bind("fixture-setup-0002")
	if err = r.reserveAuto(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	newOrder := getOrder(now)
	if err = r.processCharge(ctx, p, newOrder); err != nil {
		t.Fatal(err)
	}
	if err = r.DisableAuto(ctx); err != nil {
		t.Fatal(err)
	}
	if err = r.processCharge(ctx, p, newOrder); err != nil || m.confirmations != 2 {
		t.Fatal("revoked before confirmation", err, m.confirmations)
	}
	now = now.Add(24 * time.Hour)
	third := bind("fixture-setup-0003")
	m.mode = "sca"
	if err = r.reserveAuto(ctx, third.ID); err != nil {
		t.Fatal(err)
	}
	sca := getOrder(now)
	for range 2 {
		if err = r.processCharge(ctx, p, sca); err != nil {
			t.Fatal(err)
		}
	}
	summary, e = r.Summary(ctx)
	if e != nil || summary.Auto.State != "paused" || summary.Orders[0].State != "review" {
		t.Fatal(summary, e)
	}
	if err = r.ReviewAutoCharge(ctx, sca, true, false); err != nil {
		t.Fatal(err)
	}
	if m.confirmations != 3 {
		t.Fatal("review confirmed a second payment")
	}
	// Standard declines back off, then disable the authorization. Unlike an ambiguous
	// response, a terminal decline is never treated as a new funded payment.
	now = now.Add(24 * time.Hour)
	fourth := bind("fixture-setup-0004")
	m.mode = "decline"
	for attempt := 1; attempt <= 3; attempt++ {
		if err = r.reserveAuto(ctx, fourth.ID); err != nil {
			t.Fatal(err)
		}
		order := getOrder(now)
		for range 2 {
			if err = r.processCharge(ctx, p, order); err != nil {
				t.Fatal(err)
			}
		}
		status, e := r.Summary(ctx)
		if e != nil || status.Auto.Failures != attempt || attempt < 3 && status.Auto.Next < now.Unix()+int64(attempt)*86400 || attempt == 3 && status.Auto.State != "paused" {
			t.Fatal(status.Auto, e)
		}
		now = now.Add(time.Duration(attempt) * 24 * time.Hour)
	}
	// A worker disappears after writing its confirm intent but before a response.
	// Recovery reads the already-known PI and never issues another POST /confirm.
	last := bind("fixture-setup-0005")
	if err = r.reserveAuto(ctx, last.ID); err != nil {
		t.Fatal(err)
	}
	unknown := getOrder(now)
	if err = r.processCharge(ctx, p, unknown); err != nil {
		t.Fatal(err)
	}
	if _, err = s.platform.Raw().Exec(`UPDATE billing_auto_charges SET state='confirming',next_at=0 WHERE tenant_id=? AND order_id=?`, tid, unknown); err != nil {
		t.Fatal(err)
	}
	before := m.confirmations
	if err = r.processCharge(ctx, p, unknown); err != nil || m.confirmations != before {
		t.Fatal("ambiguous confirmation replayed", err)
	}
	if err = r.ReviewAutoCharge(ctx, unknown, true, false); err != nil {
		t.Fatal(err)
	}
	verifyWalletRenew(t, ctx, s, r, &now)
	// A refund can be delivered before the paid Checkout session itself. Recover only
	// through the persisted server quote and Stripe's official Session -> PI link.
	plans, err := s.ListPlans(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var plan Plan
	for _, v := range plans {
		if v.Active && v.MonthlyPriceMicros >= 1_000_000 && v.MonthlyPriceMicros <= 100_000_000 {
			plan = v
			break
		}
	}
	paidCents := plan.MonthlyPriceMicros / 10000
	q, err := r.quotePlan(ctx, plan.Code, 1, paidCents)
	if err != nil {
		t.Fatal(err)
	}
	termID, err := r.recordQuote(ctx, "stripe", "cs_term_prebuilt", plan.MonthlyPriceMicros, q)
	if err != nil {
		t.Fatal(err)
	}
	pi = "pi_term_intent"
	m.list = []map[string]any{{"id": "cs_term_prebuilt", "mode": "payment", "payment_intent": pi, "currency": "usd", "payment_status": "paid", "amount_total": paidCents, "metadata": map[string]string{"sakura_product": "subscription_term"}}}
	adjust("re_term", "refund.created", "succeeded", paidCents, nil, "term_refund_first")
	queue, err := r.Reviews(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rev := -1
	for _, v := range queue {
		if v.ID == termID && v.Kind == "subscription" {
			rev = v.Revision
		}
	}
	if rev < 1 {
		t.Fatal("refunded plan failed to enter review", queue)
	}
	if err = r.DecideTermReversal(ctx, termID, "end", "fixture-receipt", "finance-operator", rev); err != nil {
		t.Fatal(err)
	}
	event("evt_term_late", "checkout.session.completed", m.list[0])
	if err = r.DecideTermReversal(ctx, termID, "honor", "other", "finance-operator", rev); !errors.Is(err, ErrPaymentOrderMismatch) {
		t.Fatal("stale decision changed term", err)
	}
	// Preserve both debit and credit evidence in the export; the wallet cannot be
	// debited more than the pre-created quote, including during manual FX review.
	pi = "pi_" + getOrder(time.Date(2030, 1, 2, 0, 0, 0, 0, time.UTC))
	m.adjustments["du_fx"] = map[string]any{"id": "du_fx", "status": "lost", "currency": "usd", "amount": 500, "payment_intent": pi, "balance_transactions": []map[string]any{{"amount": -300, "currency": "eur"}}}
	event("evt_fx", "charge.dispute.closed", map[string]string{"id": "du_fx"})
	if err = r.reconcileAdjustment(ctx, p, "du_fx"); !errors.Is(err, ErrPaymentOrderMismatch) {
		t.Fatal(err)
	}
	var serial int
	if err = s.platform.Raw().QueryRow(`SELECT serial FROM billing_stripe_adjustments WHERE tenant_id=? AND object_id='du_fx'`, tid).Scan(&serial); err != nil {
		t.Fatal(err)
	}
	if err = r.ConfirmAdjustment(ctx, "du_fx", "finance-operator", "invoice-42", serial, 501); !errors.Is(err, ErrPaymentOrderMismatch) {
		t.Fatal("manual value exceeded order", err)
	}
	pre := wallet()
	if err = r.ConfirmAdjustment(ctx, "du_fx", "finance-operator", "invoice-42", serial, 250); err != nil || wallet() != pre-2_500_000 {
		t.Fatal(wallet(), pre, err)
	}
	var data bytes.Buffer
	if err = s.Export(ctx, &data, now.Add(-time.Hour).Truncate(24*time.Hour), now.Truncate(24*time.Hour), "adjustments"); err != nil || !strings.Contains(data.String(), "du_fx") {
		t.Fatal(data.String(), err)
	}
}
func verifyWalletRenew(t *testing.T, ctx context.Context, s *Service, r *PaymentRouter, now *time.Time) {
	t.Helper()
	tid, _ := tenant.RequireTenantID(ctx)
	plans, e := s.ListPlans(ctx)
	if e != nil {
		t.Fatal(e)
	}
	var plan Plan
	for _, p := range plans {
		if p.Active && p.MonthlyPriceMicros >= 1_000_000 && p.MonthlyPriceMicros <= 100_000_000 {
			plan = p
			break
		}
	}
	if plan.Code == "" {
		t.Fatal("no paid fixture plan")
	}
	cents := plan.MonthlyPriceMicros / 10000
	if _, e := r.ConfirmOfflinePlan(ctx, "ops", tid, plan.Code, "fixture-invoice-1", 1, cents); e != nil {
		t.Fatal(e)
	}
	if _, _, e = s.CreditTopUp(ctx, plan.MonthlyPriceMicros*2, LedgerTypeTopUp, "renew-funds", "", ""); e != nil {
		t.Fatal(e)
	}
	b := RenewalChoice{Enabled: true, Plan: plan.Code, Months: 1, Cap: cents, Cycles: 1, Agree: true}
	if e = s.SetRenewal(ctx, b); e != nil {
		t.Fatal(e)
	}
	terms, e := s.ListPurchasedTerms(ctx)
	if e != nil || len(terms) == 0 {
		t.Fatal(terms, e)
	}
	*now = time.Unix(terms[len(terms)-1].End, 0).UTC()
	var wg sync.WaitGroup
	out := make(chan error, 6)
	for range cap(out) {
		wg.Add(1)
		go func() { defer wg.Done(); out <- s.renewWallet(ctx) }()
	}
	wg.Wait()
	close(out)
	for e := range out {
		if e != nil {
			t.Fatal(e)
		}
	}
	var n int
	if err := s.platform.Raw().QueryRow(`SELECT COUNT(*) FROM payment_orders WHERE tenant_id=? AND provider='wallet'`, tid).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	summary, e := r.Summary(ctx)
	if e != nil || summary.Renewal.State != "completed" || summary.Renewal.Remaining != 0 {
		t.Fatal(summary, e)
	}
}
