package billing

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type autoCharge struct {
	order, tid, consent, pi, state, lease string
	amount, created                       int64
	m                                     mandate
}

func (s *Service) charge(ctx context.Context, tx *database.TenantTx, order string) (autoCharge, error) {
	var c autoCharge
	row, err := tx.QueryRowContext(ctx, `SELECT order_id,tenant_id,consent_id,COALESCE(intent_id,''),amount_cents,state,lease_id,created_at FROM billing_auto_charges WHERE tenant_id=? AND order_id=?`+s.forUpdateSuffix(), tx.TenantID(), order)
	if err != nil {
		return c, err
	}
	if err = row.Scan(&c.order, &c.tid, &c.consent, &c.pi, &c.amount, &c.state, &c.lease, &c.created); err != nil {
		return c, err
	}
	c.m, err = s.mandate(ctx, tx, c.consent)
	return c, err
}
func (c autoCharge) matches(pi stripeIntent) bool {
	return validStripeID(pi.ID, "pi_") && (c.pi == "" || c.pi == pi.ID) && pi.Metadata["sakura_order"] == c.order && pi.Metadata["sakura_product"] == "auto_topup" &&
		pi.Amount == c.amount && pi.Currency == "usd" && string(pi.Customer) == c.m.customer
}
func (r *PaymentRouter) processCharge(ctx context.Context, p *StripeCheckout, order string) error {
	s := r.billing
	now := s.nowFn().UTC()
	lease := database.NewUUIDv7Hex()
	var c autoCharge
	var action string
	err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		res, err := tx.ExecContext(ctx, `UPDATE billing_auto_charges SET lease_id=?,next_at=? WHERE tenant_id=? AND order_id=? AND next_at<=?
		  AND state IN ('new','creating','prepared','confirming','pending','review')`, lease, now.Add(2*time.Minute).Unix(), tx.TenantID(), order, now.Unix())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return nil
		}
		c, err = s.charge(ctx, tx, order)
		if err != nil {
			return err
		}
		switch c.state {
		case "new", "creating", "prepared":
			// This is the financial authorization boundary. Confirm is permitted only after a
			// local quote and a specific PaymentIntent have both been durably recorded.
			ok := c.m.State == "active" && c.m.Amount == c.amount && c.m.MonthlyCap >= c.amount && now.Unix()-c.created < 20*3600 &&
				time.Unix(c.created, 0).UTC().Format(time.DateOnly) == now.Format(time.DateOnly)
			if ok {
				err = s.owner(ctx, tx, c.m.actor)
				if err != nil && !errors.Is(err, ErrAutoConsent) {
					return err
				}
				ok = err == nil
			}
			if ok {
				row, err := tx.QueryRowContext(ctx, `SELECT available_balance_micros FROM billing_accounts WHERE tenant_id=?`+s.forUpdateSuffix(), tx.TenantID())
				if err != nil {
					return err
				}
				var balance int64
				if err = row.Scan(&balance); err != nil {
					return err
				}
				ok = balance < c.m.Threshold*10_000
			}
			if !ok {
				if _, err = tx.ExecContext(ctx, `UPDATE payment_orders SET status='cancelled' WHERE tenant_id=? AND id=? AND status='pending'`, c.tid, c.order); err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE billing_auto_charges SET state='cancelled',lease_id='',updated_at=? WHERE tenant_id=? AND order_id=?`, now.Unix(), c.tid, c.order)
				return err
			}
			next := "creating"
			action = "create"
			if c.state == "prepared" {
				next = "confirming"
				action = "confirm"
			}
			_, err = tx.ExecContext(ctx, `UPDATE billing_auto_charges SET state=?,updated_at=? WHERE tenant_id=? AND order_id=? AND lease_id=?`, next, now.Unix(), c.tid, order, lease)
			return err
		default:
			action = "inspect"
			return nil
		}
	})
	if err != nil || action == "" {
		return err
	}
	switch action {
	case "create":
		pi, err := p.createIntent(ctx, order, c.m.customer, c.m.method, c.amount)
		if err != nil {
			var status stripeHTTPError
			if errors.As(err, &status) && status >= 400 && status < 500 && status != 409 && status != 429 {
				return r.quarantineCharge(ctx, c)
			}
			return err
		}
		if !c.matches(pi) || string(pi.Method) != c.m.method || pi.Status != "requires_confirmation" {
			return r.quarantineCharge(ctx, c)
		}
		_, err = s.scoped.ExecContext(ctx, `UPDATE billing_auto_charges SET state='prepared',intent_id=?,lease_id='',next_at=?,updated_at=? WHERE tenant_id=? AND order_id=? AND state='creating' AND lease_id=?`, pi.ID, now.Unix(), now.Unix(), c.tid, order, lease)
		return err
	case "confirm":
		pi, err := p.confirmIntent(ctx, c.pi, order)
		if err == nil {
			return r.observeIntent(ctx, c, pi)
		}
		// An HTTP error does not prove that a payment failed. From this point onward
		// only GET and signed events are used for this quote; no second confirmation.
	}
	pi, err := p.getIntent(ctx, c.pi)
	if err != nil {
		return err
	}
	return r.observeIntent(ctx, c, pi)
}
func (r *PaymentRouter) observeIntent(ctx context.Context, c autoCharge, pi stripeIntent) error {
	if !c.matches(pi) {
		return r.quarantineCharge(ctx, c)
	}
	s := r.billing
	now := s.nowFn().UTC()
	if pi.Status == "succeeded" {
		if pi.Received != c.amount || string(pi.Method) != c.m.method {
			return r.quarantineCharge(ctx, c)
		}
		result, err := r.settleOrder(ctx, PaymentProviderStripe, "auto_"+c.order, "auto_paid_"+c.order, pi.Received*10_000, "USD", "自动充值")
		if err != nil || result.ReviewRequired {
			return err
		}
		if err := r.linkStripePayment(ctx, c.order, pi.ID); err != nil {
			return err
		}
		return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE billing_auto_charges SET state='paid',lease_id='',updated_at=? WHERE tenant_id=? AND order_id=?`, now.Unix(), c.tid, c.order); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET failures=0 WHERE tenant_id=? AND id=? AND state='active'`, c.tid, c.consent); err != nil {
				return err
			}
			return s.notice(ctx, tx, "auto_paid", c.order, "auto-paid:"+c.order, c.amount*10_000)
		})
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		current, err := s.charge(ctx, tx, c.order)
		if err != nil {
			return err
		}
		if current.state == "paid" || current.state == "cancelled" || current.state == "declined" {
			return nil
		}
		row, err := tx.QueryRowContext(ctx, `SELECT status FROM payment_orders WHERE tenant_id=? AND id=?`+s.forUpdateSuffix(), c.tid, c.order)
		if err != nil {
			return err
		}
		var paid string
		if err = row.Scan(&paid); err != nil {
			return err
		}
		if paid == "paid" {
			return nil
		}
		state := "pending"
		next := now.Add(5 * time.Minute)
		var pause string
		status := pi.Status
		if status == "requires_payment_method" && (pi.LastError.Code == "authentication_required" || pi.LastError.Decline == "authentication_required") {
			status = "requires_action"
		}
		switch status {
		case "processing": // Await an authenticated final state.
		case "canceled":
			state = "cancelled"
			if _, err = tx.ExecContext(ctx, `UPDATE payment_orders SET status='cancelled' WHERE tenant_id=? AND id=? AND status='pending'`, c.tid, c.order); err != nil {
				return err
			}
		case "requires_payment_method":
			state = "declined"
			if current.m.State == "active" {
				failures := current.m.Failures + 1
				until := now.Add(time.Duration(min(failures, 3)) * 24 * time.Hour)
				if failures >= 3 {
					pause = "autopay_paused"
				}
				_, err = tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET failures=?,next_at=? WHERE tenant_id=? AND id=? AND state='active'`, failures, until.Unix(), c.tid, c.consent)
				if err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, `UPDATE payment_orders SET status='failed' WHERE tenant_id=? AND id=? AND status='pending'`, c.tid, c.order); err != nil {
				return err
			}
			if err = s.notice(ctx, tx, "auto_declined", c.order, "declined:"+c.order, c.amount*10000); err != nil {
				return err
			}
		case "requires_action":
			state = "review"
			pause = "authentication_required"
			next = now.Add(24 * time.Hour)
		case "requires_confirmation":
			state = "review"
			pause = "confirmation_unknown"
			next = now.Add(24 * time.Hour)
		default:
			state = "review"
			pause = "confirmation_unknown"
			next = now.Add(24 * time.Hour)
		}
		if pause != "" && current.m.State == "active" {
			if err = r.pauseAuto(ctx, tx, current.m, pause, c.order); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE billing_auto_charges SET state=?,lease_id='',next_at=?,updated_at=? WHERE tenant_id=? AND order_id=?`, state, next.Unix(), now.Unix(), c.tid, c.order)
		return err
	})
}

// An incompatible gateway response is never used to infer payment. Only a
// previously stored intent can be inspected again; no confirmation is sent.
func (r *PaymentRouter) quarantineCharge(ctx context.Context, c autoCharge) error {
	s := r.billing
	err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		current, err := s.charge(ctx, tx, c.order)
		if err != nil {
			return err
		}
		if current.state == "paid" || current.state == "declined" || current.state == "cancelled" {
			return nil
		}
		state := "review"
		if current.pi == "" {
			state = "cancelled"
			if _, err = tx.ExecContext(ctx, `UPDATE payment_orders SET status='cancelled' WHERE tenant_id=? AND id=? AND status='pending'`, c.tid, c.order); err != nil {
				return err
			}
		}
		now := s.nowFn()
		if _, err = tx.ExecContext(ctx, `UPDATE billing_auto_charges SET state=?,lease_id='',next_at=?,updated_at=? WHERE tenant_id=? AND order_id=?`, state, now.Add(24*time.Hour).Unix(), now.Unix(), c.tid, c.order); err != nil {
			return err
		}
		if current.m.State == "active" {
			return r.pauseAuto(ctx, tx, current.m, "confirmation_unknown", c.order)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return ErrPaymentOrderMismatch
}
func (r *PaymentRouter) nativeEvent(ctx context.Context, p *StripeCheckout, ev *PaymentWebhookEvent) (*PaymentProcessResult, error) {
	switch ev.nativeKind {
	case "setup":
		return nil, r.refreshSetup(ctx, p, ev.ExternalOrderID)
	case "auto_intent":
		var tid, order string
		err := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id,order_id FROM billing_auto_charges WHERE intent_id=?`, ev.ExternalOrderID).Scan(&tid, &order)
		if errors.Is(err, sql.ErrNoRows) {
			if ev.AmountMicros > 0 {
				refs := []retiredPaymentReference{{Kind: "intent", ID: ev.ExternalOrderID}}
				return nil, r.recordRetiredStripePaid(ctx, ev, refs)
			}
			return nil, ErrPaymentOrderNotFound
		}
		if err != nil {
			return nil, err
		}
		ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
		var c autoCharge
		err = r.billing.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error { var e error; c, e = r.billing.charge(ctx, tx, order); return e })
		if err != nil {
			return nil, err
		}
		pi, err := p.getIntent(ctx, ev.ExternalOrderID)
		if err != nil {
			return nil, err
		}
		return nil, r.observeIntent(ctx, c, pi)
	case "refund", "dispute":
		return nil, r.enqueueAdjustment(ctx, ev)
	case "closed_checkout":
		var tid string
		if err := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM payment_orders WHERE provider='stripe' AND external_order_id=?`, ev.ExternalOrderID).Scan(&tid); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrPaymentOrderNotFound
			}
			return nil, err
		}
		ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
		_, err := r.billing.scoped.ExecContext(ctx, `UPDATE payment_orders SET status='failed' WHERE tenant_id=? AND provider='stripe' AND external_order_id=? AND status='pending'`, tid, ev.ExternalOrderID)
		return nil, err
	}
	return nil, nil
}
