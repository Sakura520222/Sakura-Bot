// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type planQuote struct {
	Operator string
	Code     string
	Months   int
	Grant    int64
	Grace    int
}

var ErrPlanQuote = errors.New("订阅报价已失效或套餐不可购买")

// CreatePlanCheckout fixes the price, monthly grant and grace period before the
// provider's checkout URL is disclosed. A prepaid term never renews itself.
func (r *PaymentRouter) CreatePlanCheckout(ctx context.Context, provider, key, code string, months int, expectedCents int64) (*CheckoutOrder, error) {
	if provider == PaymentProviderStripe && len(key) >= 16 && len(key) <= 64 && expectedCents >= 100 && expectedCents <= 1_000_000 {
		tid, err := tenant.RequireTenantID(ctx)
		if err != nil {
			return nil, err
		}
		claim, err := readStripeCheckout(ctx, r.billing.scoped, tid, checkoutRequestDigest(tid, provider, key), "")
		if err == nil {
			if !claim.matches(expectedCents*10_000, &planQuote{Code: code, Months: months}) {
				return nil, ErrPaymentOrderMismatch
			}
			return r.createCheckout(ctx, provider, key, expectedCents, &claim.plan)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	quote, err := r.quotePlan(ctx, code, months, expectedCents)
	if err != nil {
		return nil, err
	}
	return r.createCheckout(ctx, provider, key, expectedCents, quote)
}

func (r *PaymentRouter) quotePlan(ctx context.Context, code string, months int, expectedCents int64) (*planQuote, error) {
	if code == "" || code == "free" || (months != 1 && months != 12) {
		return nil, ErrPlanQuote
	}
	var plan Plan
	// Quotes require an enabled, persisted catalog price.
	err := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT code,monthly_price_micros,monthly_grant_micros,grace_period_days FROM plans WHERE code=? AND active=TRUE`, code).
		Scan(&plan.Code, &plan.MonthlyPriceMicros, &plan.MonthlyGrantMicros, &plan.GracePeriodDays)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPlanQuote
	}
	if err != nil {
		return nil, err
	}
	if plan.MonthlyPriceMicros <= 0 || plan.MonthlyPriceMicros%10_000 != 0 || plan.MonthlyGrantMicros < 0 || plan.GracePeriodDays < 0 || plan.MonthlyPriceMicros > math.MaxInt64/int64(months) {
		return nil, ErrPlanQuote
	}
	cents := plan.MonthlyPriceMicros * int64(months) / 10_000
	if expectedCents != cents {
		return nil, ErrPlanQuote
	}
	sub, err := r.billing.GetSubscription(ctx)
	if err != nil {
		return nil, err
	}
	if sub.PlanCode != "free" && sub.CurrentPeriodEnd == nil {
		return nil, ErrPlanQuote
	}
	return &planQuote{Code: plan.Code, Months: months, Grant: plan.MonthlyGrantMicros, Grace: plan.GracePeriodDays}, nil
}

var receiptReference = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,95}$`)

type OperationsTenant struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Plan      string `json:"plan_code"`
	PeriodEnd string `json:"period_end,omitempty"`
}

func (s *Service) OperationsTenants(ctx context.Context, after string) ([]OperationsTenant, error) {
	// Platform billing operators need only the tenant name, public ID and billing term.
	rows, err := s.platform.Raw().QueryContext(ctx, `SELECT t.id,t.name,COALESCE(sub.plan_code,'free'),COALESCE(CAST(sub.current_period_end AS CHAR),'')
		FROM tenants t LEFT JOIN tenant_subscriptions sub ON sub.tenant_id=t.id WHERE t.status='active' AND t.id>? ORDER BY t.id LIMIT 51`, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []OperationsTenant{}
	for rows.Next() {
		var v OperationsTenant
		if err := rows.Scan(&v.ID, &v.Name, &v.Plan, &v.PeriodEnd); err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	return list, rows.Err()
}

func (r *PaymentRouter) ConfirmOfflinePlan(ctx context.Context, actor, tid, code, ref string, months int, cents int64) (*PaymentProcessResult, error) {
	if actor == "" || !receiptReference.MatchString(ref) || !tenantPublicID.MatchString(tid) {
		return nil, ErrPlanQuote
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid, ActorID: actor})
	row, err := r.billing.scoped.QueryRowContext(ctx, `SELECT id AS tenant_id FROM tenants WHERE id=? AND status='active'`, tid)
	if err != nil {
		return nil, err
	}
	var found string
	if err = row.Scan(&found); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPlanQuote
	} else if err != nil {
		return nil, err
	}
	quote, err := r.quotePlan(ctx, code, months, cents)
	if err != nil {
		return nil, err
	}
	quote.Operator = actor
	const provider = "manual_plan"
	if _, err := r.recordQuote(ctx, provider, ref, cents*10_000, quote); err != nil {
		return nil, err
	}
	return r.settleOrder(ctx, provider, ref, ref, cents*10_000, "USD", "")
}

var tenantPublicID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// billingMonth keeps the original day when possible, and clamps January 31 to
// the last day of February. Every installment is anchored to the original start.
func billingMonth(t time.Time, n int) time.Time {
	first := time.Date(t.Year(), t.Month()+time.Month(n), 1, t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	lastDay := first.AddDate(0, 1, -1).Day()
	return first.AddDate(0, 0, min(t.Day(), lastDay)-1)
}

type PurchasedTerm struct {
	Plan   string `json:"plan_code"`
	Months int    `json:"months"`
	Grant  int64  `json:"monthly_grant_micros"`
	Grace  int    `json:"-"`
	Start  int64  `json:"starts_at"`
	End    int64  `json:"ends_at"`
	Posted int    `json:"months_granted"`
}

func (s *Service) activatePurchasedTerm(ctx context.Context, tx *database.TenantTx, tid, order string) error {
	row, err := tx.QueryRowContext(ctx, `SELECT id AS tenant_id FROM tenants WHERE id=?`+s.forUpdateSuffix(), tid)
	if err != nil {
		return err
	}
	var id string
	if err = row.Scan(&id); err != nil {
		return err
	}
	row, err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(p.ends_at),0) FROM billing_plan_purchases p
		LEFT JOIN billing_stripe_links l ON l.tenant_id=p.tenant_id AND l.order_id=p.order_id
		LEFT JOIN billing_paddle_adjustments a ON a.tenant_id=p.tenant_id AND a.order_id=p.order_id
		LEFT JOIN billing_stars_checkouts x ON x.tenant_id=p.tenant_id AND x.order_id=p.order_id
		WHERE p.tenant_id=? AND COALESCE(NULLIF(l.term_state,''),NULLIF(a.term_state,''),x.term_state,'')<>'ended'`, tid)
	if err != nil {
		return err
	}
	var end int64
	if err = row.Scan(&end); err != nil {
		return err
	}
	row, err = tx.QueryRowContext(ctx, `SELECT plan_code,CAST(current_period_end AS CHAR) FROM tenant_subscriptions WHERE tenant_id=?`, tid)
	if err != nil {
		return err
	}
	var code string
	var periodEnd sql.NullString
	if err = row.Scan(&code, &periodEnd); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if code != "" && code != "free" {
		if !periodEnd.Valid {
			return ErrPlanQuote
		}
		e, ok := parseDBTime(periodEnd.String)
		if !ok {
			return ErrPlanQuote
		}
		end = max(end, e.Unix())
	}
	start := max(end, s.nowFn().Unix())
	row, err = tx.QueryRowContext(ctx, `SELECT months FROM billing_plan_purchases WHERE tenant_id=? AND order_id=?`, tid, order)
	if err != nil {
		return err
	}
	var months int
	if err = row.Scan(&months); err != nil {
		return err
	}
	if months != 1 && months != 12 {
		return ErrPlanQuote
	}
	finish := billingMonth(time.Unix(start, 0).UTC(), months)
	_, err = tx.ExecContext(ctx, `UPDATE billing_plan_purchases SET starts_at=?,ends_at=?,next_grant_at=? WHERE tenant_id=? AND order_id=?`,
		start, finish.Unix(), start, tid, order)
	if err != nil {
		return err
	}
	return s.grantDueMonths(ctx, tx, tid, order)
}

func (s *Service) grantDueMonths(ctx context.Context, tx *database.TenantTx, tid, order string) error {
	row, err := tx.QueryRowContext(ctx, `SELECT p.plan_code,p.months,p.monthly_grant_micros,p.grace_days,p.starts_at,p.ends_at,p.grants_posted,
		COALESCE(NULLIF(l.term_state,''),NULLIF(a.term_state,''),x.term_state,'')
		FROM billing_plan_purchases p LEFT JOIN billing_stripe_links l ON l.tenant_id=p.tenant_id AND l.order_id=p.order_id
		LEFT JOIN billing_paddle_adjustments a ON a.tenant_id=p.tenant_id AND a.order_id=p.order_id
		LEFT JOIN billing_stars_checkouts x ON x.tenant_id=p.tenant_id AND x.order_id=p.order_id
		WHERE p.tenant_id=? AND p.order_id=?`+s.forUpdateSuffix(), tid, order)
	if err != nil {
		return err
	}
	var term PurchasedTerm
	var hold string
	if err := row.Scan(&term.Plan, &term.Months, &term.Grant, &term.Grace, &term.Start, &term.End, &term.Posted, &hold); err != nil {
		return err
	}
	if hold == "review" || hold == "ended" {
		return nil
	}
	now := s.nowFn().UTC()
	if term.Start == 0 || term.Start > now.Unix() || term.Posted >= term.Months {
		return nil
	}
	start, end := time.Unix(term.Start, 0).UTC(), time.Unix(term.End, 0).UTC()
	if term.Posted == 0 {
		// A delayed recovery may see an older paid term after a later term has activated.
		row, err = tx.QueryRowContext(ctx, `SELECT plan_code,CAST(current_period_start AS CHAR) FROM tenant_subscriptions WHERE tenant_id=?`+s.forUpdateSuffix(), tid)
		if err != nil {
			return err
		}
		var current, activeCode string
		scanErr := row.Scan(&activeCode, &current)
		if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}
		prior, ok := parseDBTime(current)
		if current != "" && !ok {
			return ErrPlanQuote
		}
		if activeCode == "free" || !prior.After(start) {
			err = s.writeSubscription(ctx, tx, tid, term.Plan, start.Format(callTimeLayout), end.Format(callTimeLayout), end.AddDate(0, 0, term.Grace).Format(callTimeLayout), now.Format(callTimeLayout))
			if err != nil {
				return err
			}
		}
	}
	for term.Posted < term.Months && !billingMonth(start, term.Posted).After(now) {
		if term.Grant > 0 {
			key := fmt.Sprintf("plan:%s:%d", order, term.Posted)
			if _, _, err := s.creditTopUpTx(ctx, tx, tid, term.Grant, LedgerTypeCreditGrant, key, order, "订阅月度 Credits"); err != nil {
				return err
			}
		}
		term.Posted++
	}
	var next int64
	if term.Posted < term.Months {
		next = billingMonth(start, term.Posted).Unix()
	}
	_, err = tx.ExecContext(ctx, `UPDATE billing_plan_purchases SET grants_posted=?,next_grant_at=? WHERE tenant_id=? AND order_id=?`, term.Posted, next, tid, order)
	return err
}

func (s *Service) ListPurchasedTerms(ctx context.Context) ([]PurchasedTerm, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.scoped.QueryContext(ctx, `SELECT plan_code,months,monthly_grant_micros,starts_at,ends_at,grants_posted FROM billing_plan_purchases
		WHERE tenant_id=? AND ends_at>? ORDER BY starts_at,order_id LIMIT 100`, tid, s.nowFn().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []PurchasedTerm{}
	for rows.Next() {
		var v PurchasedTerm
		if err := rows.Scan(&v.Plan, &v.Months, &v.Grant, &v.Start, &v.End, &v.Posted); err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}

func (s *Service) applyDuePlans(ctx context.Context) error {
	rows, err := s.platform.Raw().QueryContext(ctx, `SELECT p.tenant_id,p.order_id FROM billing_plan_purchases p
		LEFT JOIN billing_stripe_links l ON l.tenant_id=p.tenant_id AND l.order_id=p.order_id
		LEFT JOIN billing_paddle_adjustments a ON a.tenant_id=p.tenant_id AND a.order_id=p.order_id
		LEFT JOIN billing_stars_checkouts x ON x.tenant_id=p.tenant_id AND x.order_id=p.order_id
		WHERE COALESCE(NULLIF(l.term_state,''),NULLIF(a.term_state,''),x.term_state,'') NOT IN ('review','ended') AND p.next_grant_at>0 AND p.next_grant_at<=?
		AND EXISTS (SELECT 1 FROM tenants t WHERE t.id=p.tenant_id AND t.status='active') ORDER BY p.next_grant_at,p.order_id LIMIT 100`, s.nowFn().Unix())
	if err != nil {
		return err
	}
	var jobs [][2]string
	for rows.Next() {
		var job [2]string
		if err := rows.Scan(&job[0], &job[1]); err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, job)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return err
	}
	for _, job := range jobs {
		tctx := tenant.WithContext(ctx, tenant.Context{TenantID: job[0]})
		jobErr := s.scoped.WithTenantTx(tctx, nil, func(tx *database.TenantTx) error {
			row, err := tx.QueryRowContext(tctx, `SELECT id AS tenant_id FROM tenants WHERE id=?`+s.forUpdateSuffix(), job[0])
			if err != nil {
				return err
			}
			var id string
			if err := row.Scan(&id); err != nil {
				return err
			}
			return s.grantDueMonths(tctx, tx, job[0], job[1])
		})
		err = errors.Join(err, jobErr)
	}
	return err
}

func (s *Service) RunPlanGrants(ctx context.Context, logger *slog.Logger) {
	timer := time.NewTicker(30 * time.Second)
	defer timer.Stop()
	for {
		if err := s.applyDuePlans(ctx); err != nil && ctx.Err() == nil {
			logger.Error("订阅赠金处理失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}
