package billing

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestPlatformReconciliation(t *testing.T) {
	pdb, s := openBillingTestDB(t)
	_, err := pdb.Raw().Exec(`CREATE TABLE tenants (id TEXT PRIMARY KEY, slug TEXT,name TEXT,status TEXT,default_locale TEXT,timezone TEXT,created_at TEXT,updated_at TEXT);
		CREATE TABLE erased_financial_records (receipt TEXT,category TEXT,record_ref TEXT,event_time TEXT,event_type TEXT,amount_micros INTEGER,balance_micros INTEGER,currency TEXT,provider TEXT,purge_after INTEGER);`)
	if err != nil {
		t.Fatal(err)
	}
	exercisePlatformReconciliation(t, s)
}

func TestMySQLPlatformReconciliation(t *testing.T) {
	withBillingMySQL(t, func(pdb *database.PlatformDB) {
		exercisePlatformReconciliation(t, NewService(pdb, database.DialectMySQL))
	})
}

func exercisePlatformReconciliation(t *testing.T, s *Service) {
	t.Helper()
	const day = "2026-03-08"
	now := time.Date(2026, 3, 10, 14, 0, 0, 0, time.UTC)
	midnight := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	low, high := midnight.Format(callTimeLayout), midnight.AddDate(0, 0, 1).Format(callTimeLayout)
	s.nowFn = func() time.Time { return now }
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.platform.Raw().ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	id := func() string { return database.NewUUIDv7Hex() }
	seedWallet := func(state string, amount int64) string {
		t.Helper()
		tid := id()
		exec(`INSERT INTO tenants(id,slug,name,status,default_locale,timezone,created_at,updated_at) VALUES(?,?,?,?,'en-US','UTC',?,?)`,
			tid, tid, tid, state, low, low)
		if _, err := s.EnsureAccount(tenant.WithContext(ctx, tenant.Context{TenantID: tid})); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE billing_accounts SET available_balance_micros=?,reserved_exposure_micros=1 WHERE tenant_id=?`, amount, tid)
		return tid
	}
	a := seedWallet("active", 9_007_199_254_740_993)
	b := seedWallet("cooling", 7)
	deleting := seedWallet("active", 71)
	seedOrder := func(tid, provider, currency, status, date string, amount, credits int64) string {
		order := id()
		exec(`INSERT INTO payment_orders(id,tenant_id,provider,currency,status,created_at,updated_at,amount_micros,credits_micros,external_order_id,external_event_id)
		    VALUES(?,?,?,?,?,?,?,?,?,?,'')`, order, tid, provider, currency, status, date, high, amount, credits, order)
		return order
	}
	order := seedOrder(a, "stripe", "USD", "paid", low, 29, 29)
	seedOrder(b, "stripe", "USD", "paid", low, 1, 1)
	seedOrder(b, "stripe", "EUR", "pending", low, 42, 0)
	seedOrder(b, "stripe", "EUR", "pending", high, 200, 0)
	seedOrder(deleting, "stripe", "USD", "paid", low, 71, 71)
	for _, v := range []struct {
		tid    string
		amount int64
		date   string
	}{
		{a, -2, low}, {b, -3, low}, {deleting, -8, low}, {b, -9, high},
	} {
		exec(`INSERT INTO usage_ledger(public_id,tenant_id,entry_type,amount_micros,balance_after_micros,idempotency_key,reference_id,note,created_at)
		    VALUES(?,?,'ai_usage',?,0,?,'private-reference','private-note',?)`, id(), v.tid, v.amount, id(), v.date)
	}
	exec(`INSERT INTO billing_payment_movements(id,tenant_id,order_id,revision,object_id,kind,amount_micros,wallet_change,created_at)
		VALUES(?,?,?,1,'private-payment','refund',13,5,?)`, id(), a, order, midnight.Unix())
	exec(`UPDATE tenants SET status='deleting' WHERE id=?`, deleting)
	receipt := id()
	archive := func(category, provider, currency, kind string, at any, amount, wallet, expires int64) string {
		t.Helper()
		ref := id() + id()
		exec(`INSERT INTO erased_financial_records(receipt,record_ref,category,provider,currency,event_type,event_time,amount_micros,balance_micros,purge_after)
		    VALUES(?,?,?,?,?,?,?,?,?,?)`, receipt, ref, category, provider, currency, kind, at, amount, wallet, expires)
		return ref
	}
	archive("payment", "stripe", "USD", "paid", low, 71, 71, 0)
	archive("ledger", "", "USD", "ai_usage", low, -8, 63, now.Add(time.Hour).Unix())
	archive("ledger", "", "USD", "ai_usage", low, -999, 0, now.Unix())
	archive("payment_adjustment", "stripe", "USD", "refund", midnight.Unix(), 9, -3, 0)
	archive("payment_adjustment", "stripe", "USD", "refund", midnight.AddDate(0, 0, 1).Unix(), 111, 0, 0)
	lateAt := midnight.Add(7 * time.Hour)
	paymentRef := archive("late_provider_event", "stripe", "USD", "paid", midnight.Format(time.RFC3339), 9_007_199_254_740_993, 0, 0)
	reversalRef := archive("late_provider_event", "paddle", "USD", "dispute_reversal", lateAt.Format(time.RFC3339), 400, 0, now.Add(time.Hour).Unix())
	archive("late_provider_event", "paddle", "USD", "refund", lateAt.Format(time.RFC3339), 500, 0, now.Unix())
	archive("late_provider_event", "paddle", "USD", "dispute", midnight.AddDate(0, 0, 1).Format(time.RFC3339), 600, 0, 0)
	archive("late_provider_event", "stripe", "USD", "pending", lateAt.Format(time.RFC3339), 800, 0, 0)
	const rawTransaction = "txn_fixture_private_reference"
	exec(`INSERT INTO erased_financial_records(receipt,record_ref,category,provider,currency,event_type,event_time,amount_micros,balance_micros,purge_after)
		VALUES(?,?,'late_provider_event','paddle','USD','paid',?,900,0,0)`, receipt, rawTransaction, lateAt.Format(time.RFC3339))

	report, err := s.ReconcilePlatform(ctx, day, day)
	if err != nil {
		t.Fatal(err)
	}
	if report.SnapshotAt != now || report.Wallets != (ReconciliationWallets{2, "9007199254741000", "2"}) {
		t.Fatalf("unexpected wallet snapshot: %+v", report.Wallets)
	}
	check := func(rows []ReconciliationGroup, at int, source, provider, currency, code, amount, wallet string, count int64) {
		t.Helper()
		g := rows[at]
		if g.Source != source || g.Provider != provider || g.Currency != currency || g.Code != code ||
			g.AmountMicros != amount || g.Count != count || (g.WalletMicros == nil) != (wallet == "") ||
			(g.WalletMicros != nil && *g.WalletMicros != wallet) {
			t.Fatalf("unexpected group %+v", g)
		}
	}
	if len(report.Orders) != 3 || len(report.Ledger) != 2 || len(report.Adjustments) != 2 {
		t.Fatalf("unexpected reconciliation group counts: %+v", report)
	}
	check(report.Orders, 0, "live", "stripe", "EUR", "pending", "42", "0", 1)
	check(report.Orders, 1, "live", "stripe", "USD", "paid", "30", "30", 2)
	check(report.Orders, 2, "retained", "stripe", "USD", "paid", "71", "71", 1)
	check(report.Ledger, 0, "live", "", "USD", "ai_usage", "-5", "", 2)
	check(report.Ledger, 1, "retained", "", "USD", "ai_usage", "-8", "", 1)
	check(report.Adjustments, 0, "live", "stripe", "USD", "refund", "13", "5", 1)
	check(report.Adjustments, 1, "retained", "stripe", "USD", "refund", "9", "-3", 1)
	if len(report.LateProviderEvents) != 2 ||
		report.LateProviderEvents[0] != (LateProviderEvent{reversalRef, "paddle", "dispute_reversal", "USD", "400", lateAt}) ||
		report.LateProviderEvents[1] != (LateProviderEvent{paymentRef, "stripe", "paid", "USD", "9007199254740993", midnight}) {
		t.Fatalf("unexpected late provider receipts: %+v", report.LateProviderEvents)
	}
	encoded, err := json.Marshal(report.LateProviderEvents)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(receipt)) || bytes.Contains(encoded, []byte(rawTransaction)) {
		t.Fatalf("late provider evidence contains a private reference: %s", encoded)
	}
	if _, err := s.ReconcilePlatform(ctx, "2020-01-01", day); !errors.Is(err, ErrReconciliationDateRange) {
		t.Fatalf("oversized date range: %v", err)
	}
	report.Orders[0].Provider = "=formula"
	var data bytes.Buffer
	if err := report.WriteCSV(&data); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(data.String(), "private-") || strings.Contains(data.String(), deleting) ||
		strings.Contains(data.String(), paymentRef) || strings.Contains(data.String(), reversalRef) {
		t.Fatal("CSV contains private financial references")
	}
	lines, err := csv.NewReader(&data).ReadAll()
	if err != nil || len(lines) != 10 || lines[3][5] != "'=formula" || lines[9][10] != "-3" {
		t.Fatalf("CSV loss of grouped record or safe encoding: %v, %v", lines, err)
	}
}
