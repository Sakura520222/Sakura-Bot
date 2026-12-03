package billing

import (
	"context"
	"database/sql"
	"errors"
	"net/url"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type PaymentReview struct {
	ID       string `json:"id"`
	Tenant   string `json:"tenant_id"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
	Amount   int64  `json:"amount_micros"`
	Revision int    `json:"revision"`
	Currency string `json:"currency"`
}

func (r *PaymentRouter) Reviews(ctx context.Context) ([]PaymentReview, error) {
	rows, err := r.billing.platform.Raw().QueryContext(ctx, `SELECT object_id,COALESCE(tenant_id,''),kind,state,principal_micros,serial,'USD' FROM billing_stripe_adjustments WHERE state='review'
	 UNION ALL SELECT order_id,tenant_id,'subscription',term_state,loss_micros,revision,'USD' FROM billing_stripe_links WHERE term_state='review'
	 UNION ALL SELECT transaction_id,tenant_id,'paddle_adjustment',state,refund_micros+dispute_micros,serial,'USD' FROM billing_paddle_adjustments WHERE state='review'
	 UNION ALL SELECT order_id,tenant_id,'subscription',term_state,refund_micros+dispute_micros,revision,'USD' FROM billing_paddle_adjustments WHERE term_state='review'
	 UNION ALL SELECT order_id,tenant_id,'subscription',term_state,refund_micros,revision,'XTR' FROM billing_stars_checkouts WHERE term_state='review'
	 UNION ALL SELECT c.invoice_payload,c.tenant_id,'stars_history','review',o.amount_micros,0,'XTR'
	   FROM billing_stars_checkouts c JOIN payment_orders o ON o.id=c.order_id AND o.tenant_id=c.tenant_id
	   WHERE EXISTS (SELECT 1 FROM billing_stars_history_reviews v WHERE v.tenant_id=c.tenant_id AND v.order_id=c.order_id)
	 UNION ALL SELECT order_id,tenant_id,'auto_charge',state,amount_cents*10000,0,'USD' FROM billing_auto_charges WHERE state='review' ORDER BY 1 LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PaymentReview{}
	for rows.Next() {
		var v PaymentReview
		if err := rows.Scan(&v.ID, &v.Tenant, &v.Kind, &v.State, &v.Amount, &v.Revision, &v.Currency); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if r.billing.dialect != database.DialectMySQL {
		return out, nil
	}
	pending, err := r.retirementReviews(ctx)
	return append(pending, out...), err
}
func (r *PaymentRouter) RetryAdjustment(ctx context.Context, id string) error {
	if OwnStarsInvoice(id) {
		return r.retryStarsHistory(ctx, id)
	}
	var res sql.Result
	var err error
	if paddleTransactionID.MatchString(id) {
		//nolint:tenantsql // A platform financial decision only reschedules the authenticated Paddle GET.
		res, err = r.billing.platform.Raw().ExecContext(ctx, `UPDATE billing_paddle_adjustments SET state='pending',serial=serial+1,next_at=0,lease_id='',failures=0 WHERE transaction_id=? AND state='review'`, id)
	} else {
		//nolint:tenantsql // A platform financial decision only reschedules the authenticated Stripe GET.
		res, err = r.billing.platform.Raw().ExecContext(ctx, `UPDATE billing_stripe_adjustments SET state='pending',serial=serial+1,next_at=0,lease_id='',failures=0 WHERE object_id=? AND state='review'`, id)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		err = ErrPaymentOrderNotFound
	}
	return err
}
func (r *PaymentRouter) ReviewAutoCharge(ctx context.Context, order string, cancel, admin bool) error {
	p, err := r.stripe()
	if err != nil {
		return err
	}
	s := r.billing
	if admin {
		var tid string
		if err := s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM billing_auto_charges WHERE order_id=?`, order).Scan(&tid); errors.Is(err, sql.ErrNoRows) {
			return ErrPaymentOrderNotFound
		} else if err != nil {
			return err
		}
		ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	}
	var c autoCharge
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if !admin {
			tc, _ := tenant.FromContext(ctx)
			if e := s.owner(ctx, tx, tc.ActorID); e != nil {
				return e
			}
		}
		var e error
		c, e = s.charge(ctx, tx, order)
		return e
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPaymentOrderNotFound
	}
	if err != nil {
		return err
	}
	if c.pi == "" || c.state != "review" {
		return ErrPaymentOrderMismatch
	}
	pi, err := p.getIntent(ctx, c.pi)
	if err != nil {
		return err
	}
	if !c.matches(pi) {
		return ErrPaymentOrderMismatch
	}
	if cancel && (pi.Status == "requires_confirmation" || pi.Status == "requires_action" || pi.Status == "requires_payment_method") {
		if err = p.api(ctx, "POST", "payment_intents/"+c.pi+"/cancel", "sakura-cancel-"+c.order, url.Values{"cancellation_reason": {"requested_by_customer"}}, &pi); err != nil {
			return err
		}
	}
	return r.observeIntent(ctx, c, pi)
}
