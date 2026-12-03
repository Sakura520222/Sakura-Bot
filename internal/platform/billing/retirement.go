// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type retirementGateway interface {
	retirementCheckout(context.Context, string, int64, string) (retirementCheckoutResult, error)
}

type retirementOrder struct {
	id, provider, external, currency string
	amount                           int64
}

// ReconcileTenantRetirement checks a small batch of existing orders. The
// lifecycle transaction independently checks every unresolved order and claim.
// Provider requests run before a transaction is opened.
func (r *PaymentRouter) ReconcileTenantRetirement(ctx context.Context, tid string) error {
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	if err := r.billing.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		_, err := r.lockRetirementTenant(ctx, tx, tid)
		return err
	}); err != nil {
		return err
	}
	rows, err := r.billing.scoped.QueryContext(ctx, `SELECT id,provider,external_order_id,currency,amount_micros
		FROM payment_orders WHERE tenant_id=? AND status IN ('pending','failed') AND retirement_closed_at=0
		ORDER BY retirement_checked_at,id LIMIT 4`, tid)
	if err != nil {
		return err
	}
	var orders []retirementOrder
	for rows.Next() {
		var order retirementOrder
		if err := rows.Scan(&order.id, &order.provider, &order.external, &order.currency, &order.amount); err != nil {
			rows.Close()
			return err
		}
		orders = append(orders, order)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var failures []error
	for _, order := range orders {
		if err := r.reconcileRetirementOrder(ctx, tid, order); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (r *PaymentRouter) reconcileRetirementOrder(ctx context.Context, tid string, order retirementOrder) error {
	provider, _ := r.hasProvider(order.provider)
	gateway, ok := provider.(retirementGateway)
	var state retirementCheckoutResult
	var checkErr error
	if ok {
		state, checkErr = gateway.retirementCheckout(ctx, order.external, order.amount, order.currency)
	}
	if checkErr == nil && state.paid {
		_, checkErr = r.settleOrderWithIntent(ctx, order.provider, order.external, "retirement-"+order.id,
			order.amount, order.currency, "", state.intentID)
	}
	err := r.billing.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if _, err := r.lockRetirementTenant(ctx, tx, tid); err != nil {
			return err
		}
		now := r.billing.nowFn().Unix()
		closedAt := int64(0)
		if checkErr == nil && state.closedUnpaid {
			closedAt = now
		}
		if order.provider == PaymentProviderTelegramStars {
			// A cooling tenant cannot authorize a new Stars pre-checkout. A
			// pre-checkout approved earlier keeps the order open for reconciliation.
			_, err := tx.ExecContext(ctx, `UPDATE payment_orders SET retirement_checked_at=?,retirement_closed_at=CASE
				WHEN status='pending' AND EXISTS (SELECT 1 FROM billing_stars_checkouts c
				 WHERE c.tenant_id=payment_orders.tenant_id AND c.order_id=payment_orders.id
				 AND c.query_id='' AND c.charge_id IS NULL AND c.refunded_charge_id IS NULL AND c.term_state<>'review')
				 AND NOT EXISTS(SELECT 1 FROM billing_stars_history_reviews h WHERE h.tenant_id=payment_orders.tenant_id AND h.order_id=payment_orders.id)
				 THEN ? ELSE retirement_closed_at END
				WHERE tenant_id=? AND id=? AND provider=? AND retirement_closed_at=0`, now, now, tid, order.id, order.provider)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE payment_orders SET retirement_checked_at=?,retirement_closed_at=?
			WHERE tenant_id=? AND id=? AND provider=? AND external_order_id=? AND amount_micros=? AND currency=?
			AND status IN ('pending','failed') AND retirement_closed_at=0`,
			now, closedAt, tid, order.id, order.provider, order.external, order.amount, order.currency)
		return err
	})
	return errors.Join(checkErr, err)
}

func (r *PaymentRouter) lockRetirementTenant(ctx context.Context, tx *database.TenantTx, tid string) (string, error) {
	if err := r.lockPaymentTenant(ctx, tx, tid, true); err != nil {
		return "", err
	}
	// Keep the tenant lock while ensuring this is an uncancellable retirement.
	row, err := tx.QueryRowContext(ctx, `SELECT receipt FROM tenant_erasure_jobs WHERE tenant_id=? AND deadline<=?`, tid, r.billing.nowFn().Unix())
	if err != nil {
		return "", err
	}
	var receipt string
	if err := row.Scan(&receipt); errors.Is(err, sql.ErrNoRows) {
		return "", ErrPaymentOrderMismatch
	} else if err != nil {
		return "", err
	}
	return receipt, nil
}

func (r *PaymentRouter) lockPaymentTenant(ctx context.Context, tx *database.TenantTx, tid string, retirement bool) error {
	//nolint:tenantsql // Lock the authenticated tenant row itself, whose primary key is its tenant ID.
	row, err := tx.QueryRowContext(ctx, `SELECT id AS tenant_id,status FROM tenants WHERE id=?`+r.billing.forUpdateSuffix(), tid)
	if err != nil {
		return err
	}
	var id, state string
	if err := row.Scan(&id, &state); err != nil {
		return err
	}
	if id == tid && (retirement && (state == "cooling" || state == "deleting") || !retirement && (state == "active" || state == "cooling")) {
		return nil
	}
	return ErrPaymentOrderMismatch
}

// retainLateRetirementPayment stores verified evidence alongside the erasure
// receipt. The caller already holds the tenant and order locks.
func (r *PaymentRouter) retainLateRetirementPayment(ctx context.Context, tx *database.TenantTx, tid, order, provider, externalID, currency string, paid int64) (*PaymentProcessResult, error) {
	receipt, err := r.lockRetirementTenant(ctx, tx, tid)
	if err != nil {
		return nil, err
	}
	result := &PaymentProcessResult{OrderID: order, ReviewRequired: true}
	row, err := tx.QueryRowContext(ctx, `SELECT available_balance_micros FROM billing_accounts WHERE tenant_id=?`, tid)
	if err != nil {
		return nil, err
	}
	if err := row.Scan(&result.BalanceAfterMicros); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	digest := sha256.Sum256([]byte(receipt + "\x00late_payment_review\x00" + provider + "\x00" + externalID))
	//nolint:tenantsql // This evidence lives under the same anonymous retirement receipt as other retained financial records.
	insert, err := tx.ExecContext(ctx, `INSERT INTO erased_financial_records
		(receipt,category,record_ref,event_time,event_type,amount_micros,balance_micros,currency,provider)
		SELECT receipt,'checkout_review',?,?,'late_payment_review',?,0,?,?
		FROM tenant_erasure_jobs WHERE tenant_id=? AND receipt=?
		ON DUPLICATE KEY UPDATE record_ref=record_ref`,
		hex.EncodeToString(digest[:]), r.billing.nowFn().UTC().Format(callTimeLayout), paid, currency, provider, tid, receipt)
	if err != nil {
		return nil, err
	}
	n, err := insert.RowsAffected()
	result.AlreadyProcessed = n == 0
	return result, err
}

var retirementReviewReference = regexp.MustCompile(`^[a-f0-9]{32}([a-f0-9]{32})?$`)

func (r *PaymentRouter) retirementReviews(ctx context.Context) ([]PaymentReview, error) {
	now := r.billing.nowFn().Unix()
	//nolint:tenantsql // Platform owners review unresolved payments across retiring tenants.
	rows, err := r.billing.platform.Raw().QueryContext(ctx, `SELECT CONCAT('retire-order-',o.id),o.tenant_id,o.amount_micros,o.currency
		FROM payment_orders o JOIN tenant_erasure_jobs j ON j.tenant_id=o.tenant_id
		WHERE j.deadline<=? AND j.phase IN ('cooling','sql') AND o.status IN ('pending','failed') AND o.retirement_closed_at=0
		UNION ALL SELECT CONCAT('retire-stripe-',c.request_key),c.tenant_id,c.amount_micros,'USD'
		FROM billing_stripe_checkouts c JOIN tenant_erasure_jobs j ON j.tenant_id=c.tenant_id
		WHERE j.deadline<=? AND j.phase IN ('cooling','sql') AND c.order_id='' AND c.retirement_closed_at=0
		UNION ALL SELECT CONCAT('retire-paddle-',c.claim),c.tenant_id,c.amount_micros,'USD'
		FROM billing_paddle_checkouts c JOIN tenant_erasure_jobs j ON j.tenant_id=c.tenant_id
		WHERE j.deadline<=? AND j.phase IN ('cooling','sql') AND c.order_id='' AND c.retirement_closed_at=0
		ORDER BY 1 LIMIT 100`, now, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []PaymentReview
	for rows.Next() {
		item := PaymentReview{Kind: "checkout_retirement", State: "review"}
		if err := rows.Scan(&item.ID, &item.Tenant, &item.Amount, &item.Currency); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// ConfirmPaymentRetirement records an authorized operator's attestation that
// funds have been reconciled at the provider and retains an anonymous evidence digest.
func (r *PaymentRouter) ConfirmPaymentRetirement(ctx context.Context, id, operator, evidence string) error {
	evidence = strings.TrimSpace(evidence)
	if operator == "" || evidence == "" || len(evidence) > 1024 {
		return ErrPaymentOrderMismatch
	}
	part := strings.Split(id, "-")
	if len(part) != 3 || part[0] != "retire" || !retirementReviewReference.MatchString(part[2]) {
		return ErrPaymentOrderMismatch
	}
	var find, close string
	switch part[1] {
	case "order":
		find = `SELECT tenant_id FROM payment_orders WHERE id=? AND status IN ('pending','failed') AND retirement_closed_at=0`
		close = `UPDATE payment_orders SET retirement_closed_at=? WHERE tenant_id=? AND id=? AND status IN ('pending','failed') AND retirement_closed_at=0`
	case "stripe":
		find = `SELECT tenant_id FROM billing_stripe_checkouts WHERE request_key=? AND order_id='' AND retirement_closed_at=0`
		close = `UPDATE billing_stripe_checkouts SET retirement_closed_at=? WHERE tenant_id=? AND request_key=? AND order_id='' AND retirement_closed_at=0`
	case "paddle":
		find = `SELECT tenant_id FROM billing_paddle_checkouts WHERE claim=? AND order_id='' AND retirement_closed_at=0`
		close = `UPDATE billing_paddle_checkouts SET retirement_closed_at=? WHERE tenant_id=? AND claim=? AND order_id='' AND retirement_closed_at=0`
	default:
		return ErrPaymentOrderMismatch
	}
	var tid string
	if err := r.billing.platform.Raw().QueryRowContext(ctx, find, part[2]).Scan(&tid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPaymentOrderNotFound
		}
		return err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid, ActorID: operator})
	return r.billing.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		receipt, err := r.lockRetirementTenant(ctx, tx, tid)
		if err != nil {
			return err
		}
		now := r.billing.nowFn().UTC()
		result, err := tx.ExecContext(ctx, close, now.Unix(), tid, part[2])
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrPaymentOrderNotFound
		}
		// The erasure receipt salts the digest. Neither the operator's identity
		// nor the merchant's original evidence survives in the retained record.
		digest := sha256.Sum256([]byte(receipt + "\x00" + id + "\x00" + operator + "\x00" + evidence))
		//nolint:tenantsql // The retained financial audit has an anonymous erasure receipt instead of a tenant ID.
		_, err = tx.ExecContext(ctx, `INSERT INTO erased_financial_records
			(receipt,category,record_ref,event_time,event_type,amount_micros,balance_micros,currency,provider)
			SELECT ?,'checkout_review',?,?,'reconciled',0,0,'','' FROM tenant_erasure_jobs WHERE tenant_id=? AND receipt=?`,
			receipt, hex.EncodeToString(digest[:]), now.Format("2006-01-02T15:04:05Z07:00"), tid, receipt)
		return err
	})
}
