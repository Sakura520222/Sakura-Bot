package billing

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// ConfirmAdjustment is an operator attestation for a signed, already routed Stripe
// resource (for example FX settlement). It cannot create a charge, change the owner,
// or debit more than the original refund/dispute and local order in USD.
func (r *PaymentRouter) ConfirmAdjustment(ctx context.Context, id, actor, evidence string, serial int, cents int64) error {
	if !receiptReference.MatchString(evidence) || actor == "" || cents < 0 || cents > 1_000_000 {
		return ErrAutoConsent
	}
	var tid, order, kind, pi string
	err := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT a.tenant_id,a.order_id,a.kind,l.intent_id FROM billing_stripe_adjustments a JOIN billing_stripe_links l ON l.tenant_id=a.tenant_id AND l.order_id=a.order_id
		WHERE a.object_id=? AND a.state='review' AND a.serial=?`, id, serial).Scan(&tid, &order, &kind, &pi)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPaymentOrderNotFound
	}
	if err != nil {
		return err
	}
	p, err := r.stripe()
	if err != nil {
		return err
	}
	resource := "refunds/"
	if kind == "dispute" {
		resource = "disputes/"
	}
	var official adjustmentObject
	if err = p.api(ctx, "GET", resource+id, "", nil, &official); err != nil {
		return err
	}
	if official.ID != id || string(official.PI) != pi || official.Currency != "usd" || official.Amount < 1 || official.Amount > 1_000_000 || cents > official.Amount {
		return ErrPaymentOrderMismatch
	}
	if kind == "refund" && ((official.Status == "succeeded" && cents != official.Amount) || (official.Status != "succeeded" && cents != 0)) {
		return ErrPaymentOrderMismatch
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	return r.applyAdjustment(ctx, tid, order, id, kind, "", serial, official, cents, actor, evidence)
}
