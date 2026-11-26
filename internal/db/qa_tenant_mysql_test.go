package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/contracts"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLQATenantBilling(t *testing.T) {
	m := rawTestManager(t)
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	exec := func(q string, args ...any) { t.Helper(); _, e := m.DB.ExecContext(ctx, q, args...); must(e) }
	must(initSchema(ctx, m.DB))
	must(m.initLegacyReservations(ctx))
	const user int64 = 7373
	const day = "2099-03-01"
	const originalID = "chat:historic"
	exec("INSERT INTO qa_points(user_id,units) VALUES(?,70)", user)
	exec("INSERT INTO qa_checkins(user_id,billing_day,units) VALUES(?,?,20)", user, day)
	exec("INSERT INTO usage_quota(user_id,query_date,usage_count) VALUES(?,?,2)", user, day)
	exec("INSERT INTO qa_message_reservations(id,user_id,query_date,source,state,units) VALUES(?,?,?,'points','reserved',10)", originalID, user, day)
	exec("INSERT INTO qa_daily_total(billing_day,messages) VALUES(?,3)", day)
	exec("INSERT INTO qa_points_ledger(id,user_id,units,reason) VALUES(?,?,-10,'message')", originalID, user)
	for i := range 140 {
		exec("INSERT INTO usage_quota(user_id,query_date,usage_count) VALUES(?,?,1)", int64(9000+i), day)
	}
	var prior, ms []database.Migration
	for _, v := range tenantstore.P0Migrations() {
		if v.Version < 38 {
			prior = append(prior, v)
		}
		if v.Version <= 38 {
			ms = append(ms, v)
		}
	}
	lock := "test-v38-" + database.NewUUIDv7Hex()
	apply := func(items []database.Migration) []int {
		r, e := database.NewMigrationRunner(items...)
		must(e)
		r.LockName = lock
		rep, e := r.Apply(ctx, m.DB)
		must(e)
		return rep.Applied
	}
	apply(prior)
	if ids := apply(ms); len(ids) != 1 || ids[0] != 38 {
		t.Fatal("migration", ids)
	}
	if ids := apply(ms); len(ids) != 0 {
		t.Fatal("migration repeated", ids)
	}
	snapshot := func(c context.Context) BillingSnapshot {
		t.Helper()
		v, e := m.BillingSnapshot(c, user, day)
		must(e)
		return v
	}
	if v := snapshot(ctx); v.PointUnits != 70 || v.FreeUsed != 2 || !v.CheckedIn || v.SiteUsed != 3 {
		t.Fatal("original rows lost before backfill", v)
	}
	must(m.FinishReservation(ctx, originalID, false))
	must(m.FinishReservation(ctx, originalID, false))
	if v := snapshot(ctx); v.PointUnits != 80 || v.SiteUsed != 2 {
		t.Fatal("legacy refund", v)
	}
	// The data copy is not in the migration. An interrupted copy can resume,
	// including old-binary writes ahead of or behind its already committed cursor.
	done, e := m.BackfillQABatch(ctx)
	must(e)
	if done {
		t.Fatal("expected a bounded first page")
	}
	exec("UPDATE usage_quota SET usage_count=7 WHERE user_id=? AND query_date=?", user, day)
	exec("DELETE FROM usage_quota WHERE user_id=9001 AND query_date=?", day)
	exec("INSERT INTO usage_quota(user_id,query_date,usage_count) VALUES(1,?,4)", day)
	resumed := newFromDB(m.DB, nil)
	for i := 0; !done && i < 32; i++ {
		done, e = resumed.BackfillQABatch(ctx)
		must(e)
	}
	if !done {
		t.Fatal("backfill did not finish")
	}
	if v := snapshot(ctx); v.FreeUsed != 7 || v.PointUnits != 80 || v.SiteUsed != 2 {
		t.Fatal("cutover lost writes", v)
	}
	var diff int
	must(m.DB.QueryRow("SELECT COUNT(*) FROM qa_tenant_usage WHERE tenant_id=? AND community_id=? AND user_id=9001", tenant.DefaultTenantID, tenant.DefaultCommunityID).Scan(&diff))
	if diff != 0 {
		t.Fatal("backfill revived deleted row")
	}
	exec("UPDATE qa_points SET units=98 WHERE user_id=?", user)
	if snapshot(ctx).PointUnits != 98 {
		t.Fatal("post-cutover mirror missing")
	}
	// The old global lock may exist in an upgraded database but is never touched.
	exec("CREATE TABLE IF NOT EXISTS qa_billing_lock(id INT PRIMARY KEY)")
	exec("INSERT IGNORE INTO qa_billing_lock VALUES(1)")
	legacyLock, e := m.DB.BeginTx(ctx, nil)
	must(e)
	defer legacyLock.Rollback()
	must(legacyLock.QueryRow("SELECT id FROM qa_billing_lock WHERE id=1 FOR UPDATE").Scan(&diff))
	repo := tenantstore.NewRepository(database.NewPlatformDB(m.DB))
	makeTenant := func(slug string) tenant.Context {
		tn, c, e := repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		must(e)
		return tenant.Context{TenantID: tn.ID, CommunityID: c.ID}
	}
	ta, tb := makeTenant("qa-a"), makeTenant("qa-b")
	a, b := tenant.WithContext(ctx, ta), tenant.WithContext(ctx, tb)
	otherCID := database.NewUUIDv7Hex()
	exec("INSERT INTO communities(id,tenant_id,slug,name) VALUES(?,?,'second','second')", otherCID, ta.TenantID)
	local := tenant.WithContext(ctx, tenant.Context{TenantID: ta.TenantID, CommunityID: otherCID})
	malformed := tenant.WithContext(ctx, tenant.Context{TenantID: ta.TenantID})
	_, _, e = m.Checkin(malformed, user, day)
	if !errors.Is(e, tenant.ErrCrossTenantAccess) {
		t.Fatal("missing community", e)
	}
	wrong := tenant.WithContext(ctx, tenant.Context{TenantID: ta.TenantID, CommunityID: tb.CommunityID})
	_, e = m.Points(wrong, user)
	if !errors.Is(e, tenant.ErrCrossTenantAccess) {
		t.Fatal("foreign community", e)
	}
	if _, e = m.Points(tenant.WithContext(ctx, tenant.Context{}), user); !errors.Is(e, tenant.ErrMissingTenantContext) {
		t.Fatal("empty explicit tenant scope", e)
	}
	_, _, e = m.Checkin(a, -42, day)
	if e == nil {
		t.Fatal("anonymous wallet credited")
	}
	limits := contracts.QuotaLimits{UserDaily: 1, TotalDaily: 2}
	reserve := func(c context.Context, id string, user int64, day string) contracts.QuotaCheckResult {
		t.Helper()
		v, e := m.ReserveMessageOnDay(c, id, user, limits, false, day)
		must(e)
		return v
	}
	for _, c := range []context.Context{a, b, local} {
		if snapshot(c).PointUnits != 0 {
			t.Fatal("original wallet leaked")
		}
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				n, added, e := m.Checkin(c, user, day)
				if e != nil || n < 1 || n > 50 {
					t.Errorf("checkin %d %v", n, e)
				}
				if added {
					wins.Add(1)
				}
			})
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatal("duplicate checkin")
		}
		tc, _ := tenant.FromContext(c)
		exec("UPDATE qa_tenant_points SET units=100 WHERE tenant_id=? AND community_id=? AND user_id=?", tc.TenantID, tc.CommunityID, user)
		if !reserve(c, "same", user, day).Allowed || !reserve(c, "spent", user, day).Allowed || reserve(c, "excess", user+1, day).Allowed || reserve(c, "same", user, day).Allowed {
			t.Fatal("admission scoped incorrectly")
		}
		if v := snapshot(c); v.FreeUsed != 1 || v.SiteUsed != 2 || v.PointUnits != 90 || !v.CheckedIn {
			t.Fatal(v)
		}
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if e := m.FinishReservation(a, "spent", false); e != nil {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	for _, c := range []context.Context{b, local} {
		if snapshot(c).PointUnits != 90 {
			t.Fatal("foreign refund")
		}
	}
	if changed, e := m.RefundQuota(a, user, day); e != nil || changed {
		t.Fatal("keyless API refunded a message reservation", changed, e)
	}
	first := m.CheckFreeQuota(a, user, 5, 12, false)
	second := m.CheckFreeQuota(a, user, 5, 12, false)
	if !first.Allowed || !second.Allowed {
		t.Fatal("free-only admissions", first, second)
	}
	for attempt := range 2 {
		changed, e := m.RefundFreeReceipt(a, user, "", first.ReservationID)
		if e != nil || changed != (attempt == 0) {
			t.Fatal("keyed free-only reversal", attempt, changed, e)
		}
	}
	if v := snapshot(a); v.PointUnits != 100 || v.SiteUsed != 1 {
		t.Fatal("duplicate refund", v)
	}
	var ledger int
	must(m.DB.QueryRow("SELECT COUNT(*) FROM qa_tenant_points_ledger WHERE tenant_id=? AND community_id=? AND user_id=? AND reason='refund'", ta.TenantID, ta.CommunityID, user).Scan(&ledger))
	if ledger != 1 {
		t.Fatal("refund entries", ledger)
	}
	// Holding one community's exact cap row cannot serialize another tenant or
	// an unrelated community wallet/check-in.
	lockA, e := m.DB.BeginTx(ctx, &sql.TxOptions{})
	must(e)
	must(lockA.QueryRow("SELECT messages FROM qa_tenant_days WHERE tenant_id=? AND community_id=? AND billing_day=? FOR UPDATE", ta.TenantID, ta.CommunityID, day).Scan(&diff))
	timed, finish := context.WithTimeout(b, 2*time.Second)
	n, added, e := m.Checkin(timed, user+10, day)
	finish()
	if e != nil || !added || n < 1 {
		t.Fatalf("independent wallet blocked %v", e)
	}
	must(lockA.Rollback())
	must(legacyLock.Rollback())
	parallel := contracts.QuotaLimits{UserDaily: 20, TotalDaily: 4}
	var count atomic.Int32
	for i := range 16 {
		wg.Go(func() {
			r, e := m.ReserveMessageOnDay(a, fmt.Sprintf("cap-%d", i), user+int64(i), parallel, false, "2099-03-02")
			if e != nil {
				t.Error(e)
			}
			if r.Allowed {
				count.Add(1)
			}
		})
	}
	wg.Wait()
	if count.Load() != 4 {
		t.Fatal("daily concurrency", count.Load())
	}
	// Live and abandoned reservations with identical message IDs live in two
	// independent runtimes and namespaces. Restart recovery cannot steal a live one.
	worker := newFromDB(m.DB, nil)
	observer := newFromDB(m.DB, nil)
	release, e := worker.HoldQABillingRuntime(ctx, func() {})
	must(e)
	r, e := worker.ReserveMessageOnDay(a, "killed-worker", user, limits, false, "2099-03-03")
	must(e)
	if !r.Allowed {
		t.Fatal(r)
	}
	releaseB, e := observer.HoldQABillingRuntime(ctx, func() {})
	must(e)
	defer releaseB()
	r, e = observer.ReserveMessageOnDay(b, "killed-worker", user, limits, false, "2099-03-03")
	must(e)
	if !r.Allowed {
		t.Fatal(r)
	}
	recovered, e := observer.RecoverAbandonedQA(ctx)
	must(e)
	if recovered != 0 {
		t.Fatal("live ownership ignored")
	}
	release()
	recovered, e = observer.RecoverAbandonedQA(ctx)
	must(e)
	if recovered != 1 {
		t.Fatal("abandoned reservation", recovered)
	}
	state, e := observer.ReservationState(a, "killed-worker", user)
	must(e)
	if state != "refunded" {
		t.Fatal(state)
	}
	state, e = observer.ReservationState(b, "killed-worker", user)
	must(e)
	if state != "reserved" {
		t.Fatal("other runtime", state)
	}
	must(observer.FinishReservation(b, "killed-worker", true))
	recovered, e = observer.RecoverAbandonedQA(ctx)
	must(e)
	if recovered != 0 {
		t.Fatal("recovered twice")
	}
	exec("UPDATE tenants SET status='suspended' WHERE id=?", ta.TenantID)
	if _, _, e = m.Checkin(a, user, "2099-03-05"); !errors.Is(e, tenant.ErrCrossTenantAccess) {
		t.Fatal("frozen tenant modified", e)
	}
}
