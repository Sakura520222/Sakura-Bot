package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (r *PaymentRouter) linkStripePayment(ctx context.Context, order, pi string) error {
	if !validStripeID(pi, "pi_") {
		return ErrPaymentOrderMismatch
	}
	s := r.billing
	var tid string
	if err := s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM payment_orders WHERE id=? AND provider='stripe'`, order).Scan(&tid); err != nil {
		return err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		return r.linkStripePaymentInTx(ctx, tx, tid, order, pi)
	})
}

func (r *PaymentRouter) linkStripePaymentInTx(ctx context.Context, tx *database.TenantTx, tid, order, pi string) error {
	conflict := " ON DUPLICATE KEY UPDATE order_id=order_id"
	if r.billing.dialect == database.DialectSQLite {
		conflict = " ON CONFLICT DO NOTHING"
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO billing_stripe_links(order_id,tenant_id,intent_id) VALUES(?,?,?)`+conflict, order, tid, pi); err != nil {
		return err
	}
	row, err := tx.QueryRowContext(ctx, `SELECT intent_id FROM billing_stripe_links WHERE tenant_id=? AND order_id=?`, tid, order)
	if err != nil {
		return err
	}
	var saved string
	if err = row.Scan(&saved); err != nil {
		return err
	}
	if saved != pi {
		return ErrPaymentOrderMismatch
	}
	return nil
}

func (r *PaymentRouter) enqueueAdjustment(ctx context.Context, e *PaymentWebhookEvent) error {
	now := r.billing.nowFn().Unix()
	// This inbox has no tenant until Stripe's authoritative payment reference maps it
	// to a payment_orders row. Preserve a live lease when a newer signal arrives.
	insert := `INSERT INTO billing_stripe_adjustments(object_id,tenant_id,kind,serial,last_event,next_at,state,created_at,updated_at) VALUES(?,NULL,?,1,?,?,'pending',?,?)`
	end := ` ON DUPLICATE KEY UPDATE serial=serial+1,next_at=IF(lease_id='',VALUES(next_at),next_at),state='pending',last_event=VALUES(last_event),updated_at=VALUES(updated_at)`
	if r.billing.dialect == database.DialectSQLite {
		end = ` ON CONFLICT(object_id) DO UPDATE SET serial=serial+1,next_at=CASE WHEN lease_id='' THEN excluded.next_at ELSE next_at END,state='pending',last_event=excluded.last_event,updated_at=excluded.updated_at`
	}
	//nolint:tenantsql // Signed Stripe refund/dispute IDs are globally unique; routing is resolved by authoritative GET.
	_, err := r.billing.platform.Raw().ExecContext(ctx, insert+end, e.ExternalOrderID, e.nativeKind, e.ExternalEventID, now, now, now)
	return err
}

type adjustmentObject struct {
	ID, Status, Currency string
	Amount               int64
	PI                   stripeRef `json:"payment_intent"`
	Charge               stripeRef
	Transactions         []struct {
		ID, Currency string
		Amount       int64
	} `json:"balance_transactions"`
}

type stripeAdjustmentOrder struct {
	tenant, order, session string
}

func (r *PaymentRouter) adjustmentOrder(ctx context.Context, p *StripeCheckout, pi string) (stripeAdjustmentOrder, error) {
	s := r.billing
	var tid, order string
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id,order_id FROM billing_stripe_links WHERE intent_id=?`, pi).Scan(&tid, &order)
	if err == nil {
		return stripeAdjustmentOrder{tenant: tid, order: order}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return stripeAdjustmentOrder{}, err
	}
	// Handle a reversal delivered before payment success, or an old Checkout order
	// that predates stored PaymentIntent links, without using a caller-supplied tenant.
	err = s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id,order_id FROM billing_auto_charges WHERE intent_id=?`, pi).Scan(&tid, &order)
	if err == nil {
		_, err = r.nativeEvent(ctx, p, &PaymentWebhookEvent{nativeKind: "auto_intent", ExternalOrderID: pi})
		return stripeAdjustmentOrder{tenant: tid, order: order}, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return stripeAdjustmentOrder{}, err
	}
	var list struct {
		Data []struct {
			ID, Mode, Currency string
			PI                 stripeRef `json:"payment_intent"`
			Total              int64     `json:"amount_total"`
			Paid               string    `json:"payment_status"`
			Metadata           map[string]string
		}
	}
	if err = p.api(ctx, "GET", "checkout/sessions", "", url.Values{"payment_intent": {pi}, "limit": {"2"}}, &list); err != nil {
		return stripeAdjustmentOrder{}, err
	}
	var retiredSession string
	var missingOrder bool
	for _, cs := range list.Data {
		product := cs.Metadata["sakura_product"]
		if cs.Mode != "payment" || string(cs.PI) != pi || (product != "wallet" && product != "subscription_term") {
			continue
		}
		err = s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id,id FROM payment_orders WHERE provider='stripe' AND external_order_id=?`, cs.ID).Scan(&tid, &order)
		if errors.Is(err, sql.ErrNoRows) {
			missingOrder = true
			if validStripeID(cs.ID, "cs_") && cs.Paid == "paid" && cs.Currency == "usd" && cs.Total >= 100 && cs.Total <= 1_000_000 {
				if retiredSession != "" && retiredSession != cs.ID {
					return stripeAdjustmentOrder{}, ErrPaymentOrderMismatch
				}
				retiredSession = cs.ID
			}
			continue
		}
		if err != nil {
			return stripeAdjustmentOrder{}, err
		}
		if cs.Paid != "paid" || cs.Currency != "usd" || cs.Total < 100 || cs.Total > 1_000_000 {
			return stripeAdjustmentOrder{}, ErrPaymentOrderMismatch
		}
		result, err := r.settleOrderWithIntent(ctx, PaymentProviderStripe, cs.ID, "cs_reconcile_"+order, cs.Total*10_000, "USD", "", pi)
		if err != nil {
			return stripeAdjustmentOrder{tenant: tid, order: order}, err
		}
		if result.ReviewRequired {
			return stripeAdjustmentOrder{tenant: tid, order: order}, ErrPaymentOrderMismatch
		}
		return stripeAdjustmentOrder{tenant: tid, order: order}, nil
	}
	if missingOrder {
		return stripeAdjustmentOrder{session: retiredSession}, sql.ErrNoRows
	}
	return stripeAdjustmentOrder{}, nil // No local payment is associated with this Stripe account event.
}

func (r *PaymentRouter) reconcileAdjustment(ctx context.Context, p *StripeCheckout, id string) error {
	s := r.billing
	now := s.nowFn().Unix()
	lease := database.NewUUIDv7Hex()
	//nolint:tenantsql // Unmatched Stripe objects are routed from the signed event inbox.
	res, err := s.platform.Raw().ExecContext(ctx, `UPDATE billing_stripe_adjustments SET lease_id=?,next_at=? WHERE object_id=? AND state='pending' AND next_at<=?`, lease, now+120, id, now)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return nil
	}
	var kind string
	var serial, failures int
	//nolint:tenantsql // Lease-bound fetch on a globally unique Stripe resource.
	err = s.platform.Raw().QueryRowContext(ctx, `SELECT kind,serial,failures FROM billing_stripe_adjustments WHERE object_id=? AND lease_id=?`, id, lease).Scan(&kind, &serial, &failures)
	if err != nil {
		return err
	}
	err = r.readAndApplyAdjustment(ctx, p, id, kind, lease, serial)
	if err != nil {
		state := "pending"
		if failures >= 9 || errors.Is(err, ErrPaymentOrderMismatch) {
			state = "review"
		}
		//nolint:tenantsql // A newer signal must retain its own opportunity to reconcile.
		_, markErr := s.platform.Raw().ExecContext(ctx, `UPDATE billing_stripe_adjustments SET lease_id='',next_at=?,failures=failures+1,state=CASE WHEN serial=? THEN ? ELSE 'pending' END WHERE object_id=? AND lease_id=?`, now+int64(min(30<<min(failures, 8), 3600)), serial, state, id, lease)
		return errors.Join(err, markErr)
	}
	return nil
}
func (r *PaymentRouter) readAndApplyAdjustment(ctx context.Context, p *StripeCheckout, id, kind, lease string, serial int) error {
	s := r.billing
	var obj adjustmentObject
	resource := "refunds"
	if kind == "dispute" {
		resource = "disputes"
	}
	if err := p.api(ctx, "GET", resource+"/"+id, "", nil, &obj); err != nil {
		return err
	}
	if obj.ID != id || len(obj.Status) > 32 {
		return ErrPaymentOrderMismatch
	}
	if obj.PI == "" && validStripeID(string(obj.Charge), "ch_") {
		var ch struct {
			PI stripeRef `json:"payment_intent"`
		}
		if err := p.api(ctx, "GET", "charges/"+string(obj.Charge), "", nil, &ch); err != nil {
			return err
		}
		obj.PI = ch.PI
	}
	if !validStripeID(string(obj.PI), "pi_") {
		return ErrPaymentOrderMismatch
	}
	route, err := r.adjustmentOrder(ctx, p, string(obj.PI))
	if err != nil && (!errors.Is(err, sql.ErrNoRows) || route.tenant != "") {
		return err
	}
	if route.tenant == "" {
		matched, retainErr := r.recordRetiredStripeAdjustment(ctx, route.session, obj, kind)
		if retainErr != nil {
			return retainErr
		}
		if matched {
			return r.finishRetiredStripeAdjustment(ctx, id, lease, serial)
		}
		if err != nil {
			return err
		}
		//nolint:tenantsql // The payment belongs to another integration; no tenant order was found.
		_, err = s.platform.Raw().ExecContext(ctx, `UPDATE billing_stripe_adjustments SET state=CASE WHEN serial=? THEN 'unrelated' ELSE 'pending' END,lease_id='',next_at=0,completed=? WHERE object_id=? AND lease_id=?`, serial, serial, id, lease)
		return err
	}
	// Persist the route even if currency/amount needs human review.
	tid, order := route.tenant, route.order
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	if _, err = s.scoped.ExecContext(ctx, `UPDATE billing_stripe_adjustments SET tenant_id=?,order_id=? WHERE object_id=? AND lease_id=? AND (tenant_id IS NULL OR (tenant_id=? AND order_id=?))`, tid, order, id, lease, tid, order); err != nil {
		return err
	}
	loss, err := stripeAdjustmentLoss(obj, kind)
	if err != nil {
		return err
	}
	return r.applyAdjustment(ctx, tid, order, id, kind, lease, serial, obj, loss, "", "")
}

func stripeAdjustmentLoss(obj adjustmentObject, kind string) (int64, error) {
	if obj.Currency != "usd" || obj.Amount < 1 || obj.Amount > 1_000_000 {
		return 0, ErrPaymentOrderMismatch
	}
	var loss int64
	if kind == "refund" {
		switch obj.Status {
		case "succeeded":
			loss = obj.Amount
		case "failed", "canceled", "pending", "requires_action":
		default:
			return 0, ErrPaymentOrderMismatch
		}
	} else {
		if len(obj.Transactions) == 0 && !strings.HasPrefix(obj.Status, "warning_") {
			return 0, ErrPaymentOrderMismatch
		}
		for _, bt := range obj.Transactions {
			if bt.Currency != "usd" || bt.Amount < -1_000_000 || bt.Amount > 1_000_000 {
				return 0, ErrPaymentOrderMismatch
			}
			loss -= bt.Amount // Principal only. Processor dispute fees are not tenant Credits.
		}
		if loss < 0 || loss > obj.Amount {
			return 0, ErrPaymentOrderMismatch
		}
	}
	return loss, nil
}

func (r *PaymentRouter) recordRetiredStripeAdjustment(ctx context.Context, session string, obj adjustmentObject, kind string) (bool, error) {
	amount, err := stripeAdjustmentLoss(obj, kind)
	if err != nil {
		return false, nil
	}
	if kind == "dispute" && amount == 0 {
		// A zero net dispute only represents funds reinstatement when the
		// Stripe balance transactions confirm an actual credit.
		kind = "dispute_reversal"
		for _, transaction := range obj.Transactions {
			if transaction.Amount > 0 {
				amount += transaction.Amount
			}
		}
	}
	if amount == 0 || amount > obj.Amount {
		// Leave unsettled or unverified adjustments on the existing review path.
		return false, nil
	}
	refs := []retiredPaymentReference{{Kind: "intent", ID: string(obj.PI)}}
	if validStripeID(string(obj.Charge), "ch_") {
		refs = append(refs, retiredPaymentReference{Kind: "charge", ID: string(obj.Charge)})
	}
	if session != "" {
		refs = append(refs, retiredPaymentReference{Kind: "session", ID: session})
	}
	return r.recordRetiredEvent(ctx, retiredPaymentEvent{
		Provider: PaymentProviderStripe, Kind: kind, EventID: obj.ID,
		Currency: "USD", AmountMicros: amount * 10_000, References: refs,
	})
}

func (r *PaymentRouter) finishRetiredStripeAdjustment(ctx context.Context, id, lease string, serial int) error {
	//nolint:tenantsql // The depersonalized receipt replaces this globally scoped, unassigned provider work item.
	result, err := r.billing.platform.Raw().ExecContext(ctx, `DELETE FROM billing_stripe_adjustments
		WHERE object_id=? AND lease_id=? AND serial=? AND tenant_id IS NULL`, id, lease, serial)
	if err != nil {
		return err
	}
	removed, err := result.RowsAffected()
	if err != nil || removed != 0 {
		return err
	}
	//nolint:tenantsql // Preserve an update that arrived during this reconciliation and give it another lease immediately.
	_, err = r.billing.platform.Raw().ExecContext(ctx, `UPDATE billing_stripe_adjustments SET lease_id='',next_at=0
		WHERE object_id=? AND lease_id=? AND tenant_id IS NULL`, id, lease)
	return err
}

func (r *PaymentRouter) applyAdjustment(ctx context.Context, tid, order, id, kind, lease string, serial int, obj adjustmentObject, loss int64, actor, evidence string) error {
	s := r.billing
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		row, err := tx.QueryRowContext(ctx, `SELECT o.amount_micros,o.credits_micros,l.loss_micros,l.wallet_debit,l.revision,l.term_state
		 FROM payment_orders o JOIN billing_stripe_links l ON l.order_id=o.id AND l.tenant_id=o.tenant_id
		 WHERE o.tenant_id=? AND o.id=? AND o.status='paid' AND l.intent_id=?`+s.forUpdateSuffix(), tid, order, string(obj.PI))
		if err != nil {
			return err
		}
		var amount, credits, prior, debited int64
		var rev int
		var term string
		if err = row.Scan(&amount, &credits, &prior, &debited, &rev, &term); err != nil {
			return err
		}
		if obj.Amount*10000 > amount {
			return ErrPaymentOrderMismatch
		}
		res, err := tx.ExecContext(ctx, `UPDATE billing_stripe_adjustments SET provider_status=?,principal_micros=?,completed=?,state='done',lease_id='',failures=0,updated_at=?,reviewer=?,evidence=?
		 WHERE tenant_id=? AND order_id=? AND object_id=? AND lease_id=? AND serial=? AND (state='pending' OR (state='review' AND ?<>''))`, obj.Status, loss*10000, serial, s.nowFn().Unix(), actor, evidence, tid, order, id, lease, serial, actor)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			if actor != "" {
				return ErrPaymentOrderMismatch
			}
			return nil
		}
		if err = s.notice(ctx, tx, "adjustment_status", id, "adjust:"+id+":"+obj.Status, loss*10000); err != nil {
			return err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(principal_micros),0) FROM billing_stripe_adjustments WHERE tenant_id=? AND order_id=?`, tid, order)
		if err != nil {
			return err
		}
		var total int64
		if err = row.Scan(&total); err != nil {
			return err
		}
		total = min(amount, total)
		if total == prior && actor == "" {
			return nil
		}
		target := int64(0)
		if credits > 0 {
			if credits != amount {
				return ErrPaymentOrderMismatch
			}
			target = total
		}
		walletChange := debited - target
		rev++
		event := kind + "_debit"
		if total < prior {
			event = kind + "_credit"
		}
		ref := fmt.Sprintf("reversal:%s:%d", order, rev)
		if walletChange != 0 {
			if _, _, err = s.creditTopUpTx(ctx, tx, tid, walletChange, event, ref, id, "支付调整"); err != nil {
				return err
			}
		}
		if credits == 0 && term != "ended" && total != prior {
			if total > 0 {
				term = "review"
			} else {
				term = ""
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE billing_stripe_links SET loss_micros=?,wallet_debit=?,revision=?,term_state=? WHERE tenant_id=? AND order_id=?`, total, target, rev, term, tid, order); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO billing_payment_movements(id,tenant_id,order_id,revision,object_id,kind,amount_micros,wallet_change,created_at,reviewer,evidence)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?)`, database.NewUUIDv7Hex(), tid, order, rev, id, event, prior-total, walletChange, s.nowFn().Unix(), actor, evidence); err != nil {
			return err
		}
		if total > prior {
			if err = s.pausePaymentsAfterLoss(ctx, tx, tid); err != nil {
				return err
			}
		}
		return s.notice(ctx, tx, event, order, ref, prior-total)
	})
}

func (s *Service) pausePaymentsAfterLoss(ctx context.Context, tx *database.TenantTx, tid string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET state='paused' WHERE tenant_id=? AND active_marker=1 AND state IN ('active','setup','creating')`, tid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE billing_accounts SET auto_topup_enabled=FALSE WHERE tenant_id=?`, tid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE billing_wallet_renewals SET state='paused' WHERE tenant_id=? AND state='active'`, tid)
	return err
}
