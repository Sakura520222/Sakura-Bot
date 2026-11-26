package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/qaaccount"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/go-sql-driver/mysql"
)

const qaWhere = qaaccount.Predicate
const qaColumns = qaaccount.Scope

type qaScope struct {
	tid, cid string
	shadow   bool
}

func qaScopeFrom(ctx context.Context) (qaScope, error) {
	tc, ok := tenant.FromContext(ctx)
	if !ok {
		if tenant.ContextProvided(ctx) {
			return qaScope{}, tenant.ErrMissingTenantContext
		}
		return qaScope{tid: tenant.DefaultTenantID, cid: tenant.DefaultCommunityID}, nil
	}
	if tc.TenantID == tenant.DefaultTenantID && tc.CommunityID == "" {
		tc.CommunityID = tenant.DefaultCommunityID
	}
	if tc.CommunityID == "" {
		return qaScope{}, tenant.ErrCrossTenantAccess
	}
	return qaScope{tid: tc.TenantID, cid: tc.CommunityID}, nil
}
func (s qaScope) original() bool {
	return s.tid == tenant.DefaultTenantID && s.cid == tenant.DefaultCommunityID
}
func (s qaScope) args(values ...any) []any { return append([]any{s.tid, s.cid}, values...) }
func (s qaScope) table(i int) string {
	r := qaaccount.Resources[i]
	if s.original() && !s.shadow {
		return r.Legacy
	}
	return r.Table
}

const (
	qaUsage = iota
	qaDays
	qaPoints
	qaCheckins
	qaLedger
	qaReservations
)

type qaTx struct {
	*sql.Tx
	qaScope
	ctx context.Context
}

func (q qaTx) exec(query string, args ...any) error {
	_, e := q.ExecContext(q.ctx, query, args...)
	return e
}
func (q qaTx) row(query string, args ...any) *sql.Row {
	return q.QueryRowContext(q.ctx, query, args...)
}
func (q qaTx) check(active, lock bool) error {
	if q.original() {
		return nil
	} // The original standalone installation may predate platform tenants.
	sqlText := `SELECT c.id FROM communities c JOIN tenants t ON t.id=c.tenant_id WHERE c.tenant_id=? AND c.id=?`
	if active {
		sqlText += " AND t.status='active'"
	}
	if lock {
		sqlText += " FOR SHARE"
	}
	var id string
	e := q.row(sqlText, q.tid, q.cid).Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		return tenant.ErrCrossTenantAccess
	}
	return e
}
func retryableQA(e error) bool {
	var m *mysql.MySQLError
	return errors.As(e, &m) && (m.Number == 1213 || m.Number == 1205)
}

var errQADenied = errors.New("quota rejected")

func (m *Manager) qaWrite(ctx context.Context, active bool, run func(qaTx) error) error {
	s, e := qaScopeFrom(ctx)
	if e != nil {
		return e
	}
	for attempt := 0; ; attempt++ {
		tx, e := m.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if e != nil {
			return e
		}
		q := qaTx{tx, s, ctx}
		e = q.check(active, true)
		if e == nil {
			e = run(q)
		}
		if e == nil {
			return tx.Commit()
		} // An uncertain commit is never submitted again here.
		_ = tx.Rollback()
		if errors.Is(e, errQADenied) {
			return nil
		}
		if attempt >= 3 || !retryableQA(e) {
			return e
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond * time.Duration(2<<attempt)):
		}
	}
}

// After the resumable original-community backfill completes, reads use the
// tenant tables. During migration the original rows remain directly readable.
func (m *Manager) qaRead(ctx context.Context, run func(qaTx) error) error {
	s, e := qaScopeFrom(ctx)
	if e != nil {
		return e
	}
	tx, e := m.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if e != nil {
		return e
	}
	defer tx.Rollback()
	q := qaTx{tx, s, ctx}
	if e = q.check(true, false); e != nil {
		return e
	}
	if s.original() {
		var n int
		if e = q.row("SELECT COUNT(*) FROM qa_tenant_backfill WHERE "+qaWhere+" AND done=TRUE", s.args()...).Scan(&n); e != nil {
			return e
		}
		q.shadow = n == len(qaaccount.Resources)
	}
	if e = run(q); e != nil {
		return e
	}
	return tx.Commit()
}
func (q qaTx) actor(user int64) error {
	if user == 0 {
		return fmt.Errorf("invalid QA actor")
	}
	return q.exec("INSERT INTO qa_tenant_actor_locks("+qaColumns+",user_id) VALUES(?,?,?) ON DUPLICATE KEY UPDATE user_id=user_id", q.args(user)...)
}
func validQADay(day string) bool {
	d, e := time.Parse("2006-01-02", day)
	return e == nil && d.Year() >= 1000
}
func validQAKey(k string) bool {
	return k != "" && utf8.ValidString(k) && utf8.RuneCountInString(k) <= 100 && strings.TrimSpace(k) == k && !strings.ContainsRune(k, '\x00')
}
func (q qaTx) dayCount(day string) (int64, error) {
	name := q.table(qaDays)
	var n int64
	query := "SELECT messages FROM " + name + " WHERE " + qaWhere + " AND billing_day=? FOR UPDATE"
	e := q.row(query, q.args(day)...).Scan(&n)
	if e == nil {
		return n, nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return 0, e
	}
	// Pre-reservation installations tracked only free requests. Later
	// points-funded requests always updated the day's aggregate atomically.
	e = q.row("SELECT COALESCE(SUM(usage_count),0) FROM "+q.table(qaUsage)+" WHERE "+qaWhere+" AND query_date=?", q.args(day)...).Scan(&n)
	if e != nil {
		return 0, e
	}
	if e = q.exec("INSERT INTO "+name+"("+qaColumns+",billing_day,messages) VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE messages=messages", q.args(day, n)...); e != nil {
		return 0, e
	}
	e = q.row(query, q.args(day)...).Scan(&n)
	return n, e
}
func (q qaTx) usage(user int64, day string) (n int64, reset sql.NullTime, e error) {
	e = q.row("SELECT usage_count,last_reset FROM "+q.table(qaUsage)+" WHERE "+qaWhere+" AND user_id=? AND query_date=?", q.args(user, day)...).Scan(&n, &reset)
	if errors.Is(e, sql.ErrNoRows) {
		e = nil
	}
	return
}
func (q qaTx) points(user int64) (n int64, e error) {
	e = q.row("SELECT units FROM "+q.table(qaPoints)+" WHERE "+qaWhere+" AND user_id=?", q.args(user)...).Scan(&n)
	if errors.Is(e, sql.ErrNoRows) {
		e = nil
	}
	return
}
func (q qaTx) free(user int64, day string) error {
	// A globally unique legacy key may not belong to a reassigned account.
	// Lock/insert first, then mutate only its exact scoped row.
	t := q.table(qaUsage)
	if e := q.exec("INSERT INTO "+t+"("+qaColumns+",user_id,query_date,usage_count) VALUES(?,?,?,?,0) ON DUPLICATE KEY UPDATE user_id=user_id", q.args(user, day)...); e != nil {
		return e
	}
	return q.change("UPDATE "+t+" SET usage_count=usage_count+1 WHERE "+qaWhere+" AND user_id=? AND query_date=?", q.args(user, day)...)
}
func (q qaTx) change(query string, args ...any) error {
	res, e := q.ExecContext(q.ctx, query, args...)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return errors.New("QA account row missing or changed")
	}
	return nil
}
func (q qaTx) adjustPoints(user, delta int64) error {
	t := q.table(qaPoints)
	if delta > 0 {
		if e := q.exec("INSERT INTO "+t+"("+qaColumns+",user_id,units) VALUES(?,?,?,0) ON DUPLICATE KEY UPDATE user_id=user_id", q.args(user)...); e != nil {
			return e
		}
	}
	query := "UPDATE " + t + " SET units=units+? WHERE " + qaWhere + " AND user_id=? AND units>=?"
	return q.change(query, append([]any{delta}, q.args(user, max(int64(0), -delta))...)...)
}
