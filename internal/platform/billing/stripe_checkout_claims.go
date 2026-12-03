// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	stripeCheckoutClaimPrefix = "sakura_"
	stripeCheckoutRetryWindow = 20 * time.Hour
	stripeCheckoutLease       = 45 * time.Second
	stripeCheckoutTimeout     = 23 * time.Second
)

type stripeCheckoutRow struct {
	amount               int64
	plan                 planQuote
	configuration, lease string
	firstAttempt, until  int64
	order                CheckoutOrder
}

type stripeCheckoutReader interface {
	QueryRowContext(context.Context, string, ...any) (*sql.Row, error)
}

func readStripeCheckout(ctx context.Context, q stripeCheckoutReader, tenantID, key, lock string) (stripeCheckoutRow, error) {
	var c stripeCheckoutRow
	row, err := q.QueryRowContext(ctx, `SELECT c.amount_micros,c.plan_code,c.months,c.monthly_grant_micros,c.grace_days,
		c.config_digest,c.first_attempt_ms,c.lease_id,c.lease_until_ms,c.order_id,COALESCE(c.session_id,''),c.checkout_url,COALESCE(o.status,'')
		FROM billing_stripe_checkouts c LEFT JOIN payment_orders o ON o.tenant_id=c.tenant_id AND o.id=c.order_id
		WHERE c.tenant_id=? AND c.request_key=?`+lock, tenantID, key)
	if err != nil {
		return c, err
	}
	err = row.Scan(&c.amount, &c.plan.Code, &c.plan.Months, &c.plan.Grant, &c.plan.Grace,
		&c.configuration, &c.firstAttempt, &c.lease, &c.until, &c.order.ID, &c.order.ExternalID, &c.order.URL, &c.order.Status)
	return c, err
}

func (c stripeCheckoutRow) result() (*CheckoutOrder, error) {
	if c.order.ID == "" {
		return nil, ErrCheckoutPending
	}
	order := c.order
	if !validStripeID(order.ExternalID, "cs_") {
		return nil, ErrPaymentOrderMismatch
	}
	switch order.Status {
	case "paid", "failed", "cancelled":
		order.URL = ""
	case "pending":
		if order.URL == "" {
			return nil, ErrCheckoutPending
		}
		if !validStripeCheckoutURL(order.URL) {
			return nil, ErrPaymentOrderMismatch
		}
		order.Status = ""
	default:
		return nil, ErrPaymentOrderMismatch
	}
	return &order, nil
}

func (p *StripeCheckout) checkoutConfigDigest() string {
	sum := sha256.Sum256([]byte(p.secret + "\x00" + p.returnURL))
	return hex.EncodeToString(sum[:])
}

func (c stripeCheckoutRow) planQuote() *planQuote {
	if c.plan.Code == "" {
		return nil
	}
	return &c.plan
}

func (c stripeCheckoutRow) product() (label, product string) {
	if c.plan.Code == "" {
		return "Sakura-Bot Credits", "wallet"
	}
	return fmt.Sprintf("Sakura-Bot %s (%d months)", c.plan.Code, c.plan.Months), "subscription_term"
}

func (c stripeCheckoutRow) matches(amount int64, plan *planQuote) bool {
	if plan == nil {
		return c.amount == amount && c.plan.Code == "" && c.plan.Months == 0
	}
	return c.amount == amount && c.plan.Code == plan.Code && c.plan.Months == plan.Months
}

func (r *PaymentRouter) requireCheckoutTenant(ctx context.Context, tx *database.TenantTx, tid string, receipt bool) error {
	var status, owner string
	row, err := tx.QueryRowContext(ctx, `SELECT status,id AS tenant_id FROM tenants WHERE id=?`+r.billing.forUpdateSuffix(), tid)
	if err != nil {
		return err
	}
	if err = row.Scan(&status, &owner); err != nil {
		return err
	}
	if owner != tid || status != string(tenant.TenantStatusActive) && !(receipt && status == "cooling") {
		return ErrCheckoutPending
	}
	return nil
}

func (r *PaymentRouter) existingStripeRelayQuote(ctx context.Context, tx *database.TenantTx, tid, key string, amount int64, plan *planQuote) (*CheckoutOrder, error) {
	var id string
	row, err := tx.QueryRowContext(ctx, `SELECT id FROM payment_orders WHERE tenant_id=? AND provider='stripe' AND external_order_id=?`, tid, key)
	if err != nil {
		return nil, err
	}
	if err = row.Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	id, err = r.recordQuoteInTx(ctx, tx, tid, PaymentProviderStripe, key, "USD", amount, plan)
	if err != nil {
		return nil, err
	}
	return &CheckoutOrder{ID: id, ExternalID: key}, nil
}

func (r *PaymentRouter) stripeRelayCheckout(ctx context.Context, tid, key string, amount int64, plan *planQuote, enabled bool) (*CheckoutOrder, error) {
	unlock := r.billing.lockIfSQLite()
	defer unlock()
	tx, err := r.billing.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = r.requireCheckoutTenant(ctx, tx, tid, false); err != nil {
		return nil, err
	}
	claim, err := readStripeCheckout(ctx, tx, tid, key, r.billing.forUpdateSuffix())
	if err == nil {
		if !claim.matches(amount, plan) {
			return nil, ErrPaymentOrderMismatch
		}
		return claim.result()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if !enabled {
		return nil, ErrUnknownPaymentProvider
	}
	id, err := r.recordQuoteInTx(ctx, tx, tid, PaymentProviderStripe, key, "USD", amount, plan)
	if err != nil {
		return nil, err
	}
	return &CheckoutOrder{ID: id, ExternalID: key}, tx.Commit()
}

func (r *PaymentRouter) createStripeCheckout(ctx context.Context, p *StripeCheckout, key string, cents int64, plan *planQuote) (*CheckoutOrder, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stripeCheckoutTimeout)
	defer cancel()

	claim, previous, err := r.reserveStripeCheckout(ctx, p, tid, key, cents*10_000, plan)
	if err != nil || previous != nil {
		return previous, err
	}
	label, product := claim.product()
	session, link, err := p.create(ctx, cents, key, label, product)
	if err != nil {
		if errors.Is(err, errStripeCreateNoRetry) {
			_, saveErr := r.billing.scoped.ExecContext(ctx, `UPDATE billing_stripe_checkouts SET lease_until_ms=?
				WHERE tenant_id=? AND request_key=? AND lease_id=? AND order_id=''`,
				claim.firstAttempt+stripeCheckoutRetryWindow.Milliseconds(), tid, key, claim.lease)
			err = errors.Join(err, saveErr)
		}
		return nil, errors.Join(ErrCheckoutPending, err)
	}
	return r.bindStripeCheckout(ctx, tid, key, session, link, claim.lease, nil)
}

func (r *PaymentRouter) reserveStripeCheckout(ctx context.Context, p *StripeCheckout, tid, key string, amount int64, plan *planQuote) (stripeCheckoutRow, *CheckoutOrder, error) {
	var claim stripeCheckoutRow
	unlock := r.billing.lockIfSQLite()
	defer unlock()
	tx, err := r.billing.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return claim, nil, err
	}
	defer tx.Rollback()
	if err = r.requireCheckoutTenant(ctx, tx, tid, false); err != nil {
		return claim, nil, err
	}
	legacy, err := r.existingStripeRelayQuote(ctx, tx, tid, key, amount, plan)
	if err != nil || legacy != nil {
		return claim, legacy, err
	}
	now := r.billing.nowFn().UnixMilli()
	lease, config := database.NewUUIDv7Hex(), p.checkoutConfigDigest()
	var terms planQuote
	if plan != nil {
		terms = *plan
	}
	insert := `INSERT INTO billing_stripe_checkouts(tenant_id,request_key,amount_micros,plan_code,months,monthly_grant_micros,grace_days,
		config_digest,first_attempt_ms,lease_id,lease_until_ms,order_id,session_id,checkout_url) VALUES(?,?,?,?,?,?,?,?,?,?,?,'',NULL,'')`
	if r.billing.dialect == database.DialectMySQL {
		insert += " ON DUPLICATE KEY UPDATE request_key=request_key"
	} else {
		insert += " ON CONFLICT(tenant_id,request_key) DO NOTHING"
	}
	if _, err = tx.ExecContext(ctx, insert, tid, key, amount, terms.Code, terms.Months, terms.Grant, terms.Grace,
		config, now, lease, now+stripeCheckoutLease.Milliseconds()); err != nil {
		return claim, nil, err
	}
	claim, err = readStripeCheckout(ctx, tx, tid, key, r.billing.forUpdateSuffix())
	if err != nil {
		return claim, nil, err
	}
	if !claim.matches(amount, plan) {
		return claim, nil, ErrPaymentOrderMismatch
	}
	if claim.order.ID != "" {
		previous, err := claim.result()
		return claim, previous, err
	}
	if claim.lease != lease {
		if claim.configuration != config || now < claim.firstAttempt || now-claim.firstAttempt >= stripeCheckoutRetryWindow.Milliseconds() || claim.until > now {
			return claim, nil, ErrCheckoutPending
		}
		if _, err = tx.ExecContext(ctx, `UPDATE billing_stripe_checkouts SET lease_id=?,lease_until_ms=? WHERE tenant_id=? AND request_key=?`,
			lease, now+stripeCheckoutLease.Milliseconds(), tid, key); err != nil {
			return claim, nil, err
		}
		claim.lease = lease
	}
	return claim, nil, tx.Commit()
}

func (r *PaymentRouter) bindStripeWebhookClaim(ctx context.Context, event *PaymentWebhookEvent) error {
	key := strings.TrimPrefix(event.checkoutClaim, stripeCheckoutClaimPrefix)
	if !stripeRelayOrderID.MatchString(key) || !validStripeID(event.ExternalOrderID, "cs_") || event.Currency != "USD" || event.AmountMicros <= 0 {
		return ErrPaymentOrderMismatch
	}
	var tid string
	//nolint:tenantsql // Route authenticated Stripe metadata through the globally unique checkout claim before establishing tenant scope.
	err := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM billing_stripe_checkouts WHERE request_key=?`, key).Scan(&tid)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPaymentOrderNotFound
	}
	if err != nil {
		return err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	_, err = r.bindStripeCheckout(ctx, tid, key, event.ExternalOrderID, "", "", event)
	return err
}

func (r *PaymentRouter) bindStripeCheckout(ctx context.Context, tid, key, session, link, lease string, event *PaymentWebhookEvent) (*CheckoutOrder, error) {
	unlock := r.billing.lockIfSQLite()
	defer unlock()
	tx, err := r.billing.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = r.requireCheckoutTenant(ctx, tx, tid, event != nil); err != nil {
		return nil, err
	}
	claim, err := readStripeCheckout(ctx, tx, tid, key, r.billing.forUpdateSuffix())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPaymentOrderNotFound
	}
	if err != nil {
		return nil, err
	}
	if event != nil {
		_, product := claim.product()
		if claim.amount != event.AmountMicros || product != event.checkoutProduct {
			return nil, ErrPaymentOrderMismatch
		}
	}
	if claim.order.ID != "" {
		if claim.order.ExternalID != session {
			return nil, ErrPaymentOrderMismatch
		}
		if event != nil {
			return nil, nil
		}
		return claim.result()
	}
	if r.billing.dialect == database.DialectMySQL {
		row, err := tx.QueryRowContext(ctx, `SELECT retirement_closed_at FROM billing_stripe_checkouts WHERE tenant_id=? AND request_key=?`, tid, key)
		if err != nil {
			return nil, err
		}
		var closedAt int64
		if err := row.Scan(&closedAt); err != nil {
			return nil, err
		}
		if closedAt != 0 {
			return nil, ErrPaymentOrderMismatch
		}
	}
	if event == nil && (claim.lease != lease || claim.until <= r.billing.nowFn().UnixMilli()) {
		return nil, ErrCheckoutPending
	}
	id, err := r.recordQuoteInTx(ctx, tx, tid, PaymentProviderStripe, session, "USD", claim.amount, claim.planQuote())
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE billing_stripe_checkouts SET order_id=?,session_id=?,checkout_url=?,lease_id='',lease_until_ms=0
		WHERE tenant_id=? AND request_key=?`, id, session, link, tid, key); err != nil {
		return nil, err
	}
	return &CheckoutOrder{ID: id, ExternalID: session, URL: link}, tx.Commit()
}
