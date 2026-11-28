package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type Renewal struct {
	Version   int    `json:"version"`
	State     string `json:"state"`
	Plan      string `json:"plan_code"`
	Months    int    `json:"months"`
	Cap       int64  `json:"cap_cents"`
	Remaining int    `json:"remaining"`
	End       int64  `json:"term_end"`
	actor     string
}
type RenewalChoice struct {
	Version int    `json:"version"`
	Enabled bool   `json:"enabled"`
	Plan    string `json:"plan_code"`
	Months  int    `json:"months"`
	Cap     int64  `json:"cap_cents"`
	Cycles  int    `json:"cycles"`
	Agree   bool   `json:"agree"`
}

func (s *Service) renewal(ctx context.Context, tx *database.TenantTx) (Renewal, error) {
	r := Renewal{State: "off"}
	row, err := tx.QueryRowContext(ctx, `SELECT actor_id,version,state,plan_code,months,cap_cents,remaining,term_end FROM billing_wallet_renewals WHERE tenant_id=?`+s.forUpdateSuffix(), tx.TenantID())
	if err != nil {
		return r, err
	}
	err = row.Scan(&r.actor, &r.Version, &r.State, &r.Plan, &r.Months, &r.Cap, &r.Remaining, &r.End)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}
func (s *Service) lastPurchased(ctx context.Context, tx *database.TenantTx) (string, int64, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT p.plan_code,p.ends_at FROM billing_plan_purchases p LEFT JOIN billing_stripe_links l ON l.order_id=p.order_id AND l.tenant_id=p.tenant_id
	 LEFT JOIN billing_paddle_adjustments a ON a.tenant_id=p.tenant_id AND a.order_id=p.order_id
	 LEFT JOIN billing_stars_checkouts x ON x.tenant_id=p.tenant_id AND x.order_id=p.order_id
	 WHERE p.tenant_id=? AND p.ends_at>0 AND COALESCE(NULLIF(l.term_state,''),NULLIF(a.term_state,''),x.term_state,'') NOT IN ('review','ended') ORDER BY p.ends_at DESC,p.order_id DESC LIMIT 1`, tx.TenantID())
	var code string
	var end int64
	if err == nil {
		err = row.Scan(&code, &end)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrPlanQuote
	}
	return code, end, err
}
func (s *Service) renewalQuote(ctx context.Context, tx *database.TenantTx, code string, months int, cap int64) (planQuote, int64, error) {
	var q planQuote
	var price int64
	if code == "" || code == "free" || (months != 1 && months != 12) {
		return q, 0, ErrPlanQuote
	}
	row, err := tx.QueryRowContext(ctx, `SELECT p.code,p.monthly_price_micros,p.monthly_grant_micros,p.grace_period_days FROM plans p JOIN billing_accounts a ON a.tenant_id=? WHERE p.code=? AND p.active=TRUE`+s.forUpdateSuffix(), tx.TenantID(), code)
	if err != nil {
		return q, 0, err
	}
	err = row.Scan(&q.Code, &price, &q.Grant, &q.Grace)
	if errors.Is(err, sql.ErrNoRows) {
		return q, 0, ErrPlanQuote
	}
	if err != nil {
		return q, 0, err
	}
	q.Months = months
	if price <= 0 || price%10_000 != 0 || price > 1_000_000*10_000 || q.Grant < 0 || q.Grace < 0 {
		return q, 0, ErrPlanQuote
	}
	cents := price / 10_000 * int64(months)
	if cents < 100 || cents > cap {
		return q, 0, ErrPlanQuote
	}
	return q, cents, nil
}
func (s *Service) SetRenewal(ctx context.Context, b RenewalChoice) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	if b.Enabled && (!b.Agree || b.Cycles < 1 || b.Cycles > 12 || b.Cap < 100 || b.Cap > 1_000_000) {
		return ErrAutoConsent
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.owner(ctx, tx, tc.ActorID); err != nil {
			return err
		}
		prev, err := s.renewal(ctx, tx)
		if err != nil {
			return err
		}
		if prev.Version != b.Version {
			return ErrAutoConsent
		}
		now := s.nowFn().Unix()
		if !b.Enabled && prev.Version == 0 {
			return nil
		}
		if !b.Enabled {
			b.Plan = ""
			b.Months = 0
			b.Cap = 0
			b.Cycles = 0
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO billing_renewal_versions(tenant_id,version,actor_id,enabled,plan_code,months,cap_cents,cycles,accepted_at) VALUES(?,?,?,?,?,?,?,?,?)`, tc.TenantID, prev.Version+1, tc.ActorID, b.Enabled, b.Plan, b.Months, b.Cap, b.Cycles, now); err != nil {
			return err
		}
		if !b.Enabled {
			_, err = tx.ExecContext(ctx, `UPDATE billing_wallet_renewals SET state='off',remaining=0,version=version+1,updated_at=? WHERE tenant_id=?`, now, tc.TenantID)
			return err
		}
		code, end, err := s.lastPurchased(ctx, tx)
		if err != nil {
			return err
		}
		if end <= now || code != b.Plan {
			return ErrPlanQuote
		}
		if _, _, err = s.renewalQuote(ctx, tx, b.Plan, b.Months, b.Cap); err != nil {
			return err
		}
		if prev.Version == 0 {
			_, err = tx.ExecContext(ctx, `INSERT INTO billing_wallet_renewals(tenant_id,actor_id,version,state,plan_code,months,cap_cents,remaining,term_end,next_at,updated_at) VALUES(?,?,1,'active',?,?,?,?,?,?,?)`, tc.TenantID, tc.ActorID, b.Plan, b.Months, b.Cap, b.Cycles, end, end, now)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE billing_wallet_renewals SET actor_id=?,version=version+1,state='active',plan_code=?,months=?,cap_cents=?,remaining=?,term_end=?,next_at=?,updated_at=? WHERE tenant_id=?`, tc.ActorID, b.Plan, b.Months, b.Cap, b.Cycles, end, end, now, tc.TenantID)
		}
		if err != nil {
			return err
		}
		return s.notice(ctx, tx, "renewal_enabled", b.Plan, fmt.Sprintf("renew-consent:%d", prev.Version+1), b.Cap*10_000)
	})
}
func (s *Service) renewWallet(ctx context.Context) error {
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		r, err := s.renewal(ctx, tx)
		if err != nil {
			return err
		}
		now := s.nowFn().UTC()
		if r.State != "active" || r.Remaining < 1 || r.End > now.Unix() {
			return nil
		}
		pause := func(why string) error {
			if _, err := tx.ExecContext(ctx, `UPDATE billing_wallet_renewals SET state='paused',updated_at=? WHERE tenant_id=?`, now.Unix(), tx.TenantID()); err != nil {
				return err
			}
			return s.notice(ctx, tx, why, r.Plan, fmt.Sprintf("renew-paused:%d:%d", r.Version, r.End), r.Cap*10_000)
		}
		if err = s.owner(ctx, tx, r.actor); err != nil {
			if errors.Is(err, ErrAutoConsent) {
				return pause("owner_changed")
			}
			return err
		}
		code, end, err := s.lastPurchased(ctx, tx)
		if err != nil {
			if errors.Is(err, ErrPlanQuote) {
				return pause("renewal_price_changed")
			}
			return err
		}
		if code != r.Plan {
			return pause("renewal_price_changed")
		}
		if end > now.Unix() {
			_, err = tx.ExecContext(ctx, `UPDATE billing_wallet_renewals SET term_end=?,next_at=? WHERE tenant_id=?`, end, end, tx.TenantID())
			return err
		}
		q, cents, err := s.renewalQuote(ctx, tx, r.Plan, r.Months, r.Cap)
		if err != nil {
			if errors.Is(err, ErrPlanQuote) {
				return pause("renewal_price_changed")
			}
			return err
		}
		row, err := tx.QueryRowContext(ctx, `SELECT available_balance_micros,reserved_exposure_micros FROM billing_accounts WHERE tenant_id=?`+s.forUpdateSuffix(), tx.TenantID())
		if err != nil {
			return err
		}
		var balance, reserved int64
		if err = row.Scan(&balance, &reserved); err != nil {
			return err
		}
		amount := cents * 10_000
		if balance < amount || balance-amount < reserved {
			return pause("renewal_insufficient")
		}
		id := database.NewUUIDv7Hex()
		ref := fmt.Sprintf("renew:%s:%d:%d", tx.TenantID(), r.Version, r.End)
		_, err = tx.ExecContext(ctx, `INSERT INTO payment_orders(id,tenant_id,provider,external_order_id,external_event_id,amount_micros,currency,credits_micros,status,created_at,updated_at)
		 VALUES(?,?,'wallet',?,?,?,'USD',0,'paid',?,?)`, id, tx.TenantID(), ref, ref, amount, now.Format(callTimeLayout), now.Format(callTimeLayout))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO billing_plan_purchases(order_id,tenant_id,plan_code,months,monthly_grant_micros,grace_days,operator_id) VALUES(?,?,?,?,?,?,?)`, id, tx.TenantID(), q.Code, q.Months, q.Grant, q.Grace, r.actor)
		if err != nil {
			return err
		}
		if _, _, err = s.creditTopUpTx(ctx, tx, tx.TenantID(), -amount, "plan_renewal", ref, id, "钱包续期"); err != nil {
			return err
		}
		if err = s.activatePurchasedTerm(ctx, tx, tx.TenantID(), id); err != nil {
			return err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT ends_at FROM billing_plan_purchases WHERE tenant_id=? AND order_id=?`, tx.TenantID(), id)
		if err != nil {
			return err
		}
		var next int64
		if err = row.Scan(&next); err != nil {
			return err
		}
		state := "active"
		if r.Remaining == 1 {
			state = "completed"
		}
		if _, err = tx.ExecContext(ctx, `UPDATE billing_wallet_renewals SET remaining=remaining-1,state=?,term_end=?,next_at=?,updated_at=? WHERE tenant_id=?`, state, next, next, now.Unix(), tx.TenantID()); err != nil {
			return err
		}
		return s.notice(ctx, tx, "wallet_renewed", id, "renewed:"+id, amount)
	})
}

func (r *PaymentRouter) DecideTermReversal(ctx context.Context, order, decision, evidence, actor string, revision int) error {
	if (decision != "honor" && decision != "end") || !receiptReference.MatchString(evidence) || actor == "" {
		return ErrAutoConsent
	}
	s := r.billing
	var tid, provider string
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id,provider FROM payment_orders WHERE id=? AND provider IN ('stripe','paddle','telegram_stars')`, order).Scan(&tid, &provider)
	if err != nil {
		return err
	}
	read := `SELECT l.term_state,l.revision,p.plan_code,p.starts_at,p.ends_at FROM billing_stripe_links l
		JOIN billing_plan_purchases p ON p.order_id=l.order_id AND p.tenant_id=l.tenant_id WHERE l.tenant_id=? AND l.order_id=?`
	write := `UPDATE billing_stripe_links SET term_state=?,reviewer=?,evidence=?,revision=revision+1 WHERE tenant_id=? AND order_id=?`
	switch provider {
	case PaymentProviderPaddle:
		read = `SELECT a.term_state,a.revision,p.plan_code,p.starts_at,p.ends_at FROM billing_paddle_adjustments a
			JOIN billing_plan_purchases p ON p.order_id=a.order_id AND p.tenant_id=a.tenant_id WHERE a.tenant_id=? AND a.order_id=?`
		write = `UPDATE billing_paddle_adjustments SET term_state=?,reviewer=?,evidence=?,revision=revision+1 WHERE tenant_id=? AND order_id=?`
	case PaymentProviderTelegramStars:
		read = `SELECT x.term_state,x.revision,p.plan_code,p.starts_at,p.ends_at FROM billing_stars_checkouts x
			JOIN billing_plan_purchases p ON p.order_id=x.order_id AND p.tenant_id=x.tenant_id WHERE x.tenant_id=? AND x.order_id=?`
		write = `UPDATE billing_stars_checkouts SET term_state=?,reviewer=?,evidence=?,revision=revision+1 WHERE tenant_id=? AND order_id=?`
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		row, err := tx.QueryRowContext(ctx, read+s.forUpdateSuffix(), tid, order)
		if err != nil {
			return err
		}
		var state, plan string
		var rev int
		var start, end int64
		if err = row.Scan(&state, &rev, &plan, &start, &end); err != nil {
			return err
		}
		if state != "review" || rev != revision {
			return ErrPaymentOrderMismatch
		}
		out := "honored"
		if decision == "end" {
			out = "ended"
			if _, err = tx.ExecContext(ctx, `UPDATE billing_plan_purchases SET next_grant_at=0 WHERE tenant_id=? AND order_id=?`, tid, order); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE tenant_subscriptions SET plan_code='free',status='active',current_period_end=NULL,grace_until=NULL WHERE tenant_id=? AND plan_code=? AND current_period_start=? AND current_period_end=?`, tid, plan, time.Unix(start, 0).UTC().Format(callTimeLayout), time.Unix(end, 0).UTC().Format(callTimeLayout)); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, write, out, actor, evidence, tid, order); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO billing_payment_movements(id,tenant_id,order_id,revision,object_id,kind,amount_micros,wallet_change,created_at,reviewer,evidence) VALUES(?,?,?,?,?,?,0,0,?,?,?)`, database.NewUUIDv7Hex(), tid, order, rev+1, order, "term_"+out, s.nowFn().Unix(), actor, evidence); err != nil {
			return err
		}
		return s.notice(ctx, tx, "term_"+out, order, fmt.Sprintf("term-review:%s:%d", order, rev+1), 0)
	})
}
