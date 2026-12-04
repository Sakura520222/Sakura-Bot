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

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type starsHistoryOrder struct{ tenant, order, invoice string }

func starsRefundKey(bot int64, charge string, buyer, amount int64) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%d\x00%d", bot, charge, buyer, amount)))
	return hex.EncodeToString(digest[:])
}

func (r *PaymentRouter) reconcileStarsEntry(ctx context.Context, bot int64, e starsHistoryEntry) error {
	partner, refund := e.Source, e.Receiver != nil
	if refund && partner == nil {
		partner = e.Receiver
	} else if refund {
		return nil
	}
	if partner == nil || partner.Type != "user" || partner.TransactionType != "invoice_payment" ||
		partner.Subscription != 0 || partner.User.ID <= 0 {
		return nil
	}
	invoice := partner.InvoicePayload
	if invoice != "" && !OwnStarsInvoice(invoice) {
		return nil
	}
	if invoice == "" && len(e.ID) > 512 {
		return nil
	}
	tgt, err := r.starsHistoryOrder(ctx, bot, invoice, e.ID)
	if errors.Is(err, sql.ErrNoRows) && e.Nanostars == 0 {
		matched, retainedErr := r.recordRetiredStarsReceipt(ctx, bot, invoice, e.ID, e.Amount, refund)
		if retainedErr != nil || matched {
			return retainedErr
		}
	}
	if errors.Is(err, sql.ErrNoRows) && invoice == "" {
		if e.Nanostars != 0 || e.Amount < 1 || e.Amount > 1_000_000 {
			return nil
		}
		candidates, err := r.pendingStarsHistoryOrders(ctx, bot, partner.User.ID, e.Amount)
		if err != nil {
			return err
		}
		if !refund {
			for _, c := range candidates {
				if err := r.flagStarsHistoryReview(ctx, c, false, true); err != nil {
					return err
				}
			}
			return nil
		}
		seen := make(map[string]bool, len(candidates))
		for _, c := range candidates {
			if seen[c.tenant] {
				continue
			}
			seen[c.tenant] = true
			if err = r.rememberStarsRefund(ctx, c.tenant, bot, e.ID, partner.User.ID, e.Amount); err != nil {
				return err
			}
		}
		// A Webhook can link the payment while a refund is being observed.
		tgt, err = r.starsHistoryOrder(ctx, bot, "", e.ID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if e.Nanostars != 0 || len(e.ID) > 512 {
		return r.flagStarsHistoryReview(ctx, tgt, refund, false)
	}
	if invoice != "" {
		linked, err := r.starsHistoryOrder(ctx, bot, "", e.ID)
		if err == nil && linked.order != tgt.order {
			return r.flagStarsHistoryReview(ctx, tgt, refund, false)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	err = r.RecordStarsReceipt(ctx, bot, partner.User.ID, StarsReceipt{
		InvoicePayload: tgt.invoice, Currency: "XTR", Total: e.Amount, ChargeID: e.ID,
	}, refund)
	if errors.Is(err, ErrPaymentOrderMismatch) {
		return r.flagStarsHistoryReview(ctx, tgt, refund, false)
	}
	if errors.Is(err, ErrPaymentOrderNotFound) {
		return nil
	}
	return err
}

func (r *PaymentRouter) starsHistoryOrder(ctx context.Context, bot int64, invoice, charge string) (starsHistoryOrder, error) {
	var dst starsHistoryOrder
	query, key := `SELECT tenant_id,order_id,invoice_payload FROM billing_stars_checkouts WHERE bot_id=? AND invoice_payload=?`, invoice
	if invoice == "" {
		query, key = `SELECT tenant_id,order_id,invoice_payload FROM billing_stars_checkouts WHERE bot_id=? AND charge_id=?`, charge
	}
	//nolint:tenantsql // A server-authenticated Bot ledger entry is routed by its exact invoice or charge ID.
	err := r.billing.platform.Raw().QueryRowContext(ctx, query, bot, key).Scan(&dst.tenant, &dst.order, &dst.invoice)
	return dst, err
}

func (r *PaymentRouter) pendingStarsHistoryOrders(ctx context.Context, bot, buyer, amount int64) ([]starsHistoryOrder, error) {
	//nolint:tenantsql // Payer and amount discover review candidates only; they never authorize a payment.
	rows, err := r.billing.platform.Raw().QueryContext(ctx, `SELECT c.tenant_id,c.order_id,c.invoice_payload FROM billing_stars_checkouts c
		JOIN payment_orders o ON o.id=c.order_id AND o.tenant_id=c.tenant_id
		WHERE c.bot_id=? AND c.payer_id=? AND c.query_id<>'' AND c.charge_id IS NULL
		AND o.provider='telegram_stars' AND o.currency='XTR' AND o.amount_micros=? AND o.status='pending'`, bot, buyer, amount*starsMicros)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []starsHistoryOrder
	for rows.Next() {
		var x starsHistoryOrder
		if err := rows.Scan(&x.tenant, &x.order, &x.invoice); err != nil {
			return nil, err
		}
		list = append(list, x)
	}
	return list, rows.Err()
}

func (r *PaymentRouter) rememberStarsRefund(ctx context.Context, tid string, bot int64, charge string, buyer, amount int64) error {
	s := r.billing
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		// Serialize with payment confirmation for every matching pending
		// order. A later sale can match the exact fingerprint, never the
		// payer/amount candidate set alone.
		rows, err := tx.QueryContext(ctx, `SELECT c.order_id FROM billing_stars_checkouts c JOIN payment_orders o
			ON o.id=c.order_id AND o.tenant_id=c.tenant_id WHERE c.tenant_id=? AND c.bot_id=? AND c.payer_id=?
			AND c.query_id<>'' AND c.charge_id IS NULL AND o.provider='telegram_stars' AND o.currency='XTR'
			AND o.amount_micros=? AND o.status='pending' ORDER BY c.order_id`+s.forUpdateSuffix(), tid, bot, buyer, amount*starsMicros)
		if err != nil {
			return err
		}
		found := false
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			found = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil || !found {
			return err
		}
		insert := `INSERT INTO billing_stars_history_refunds(tenant_id,bot_id,receipt_key) VALUES(?,?,?)`
		if s.dialect == database.DialectMySQL {
			insert += " ON DUPLICATE KEY UPDATE receipt_key=receipt_key"
		} else {
			insert += " ON CONFLICT(tenant_id,bot_id,receipt_key) DO NOTHING"
		}
		_, err = tx.ExecContext(ctx, insert, tid, bot, starsRefundKey(bot, charge, buyer, amount))
		return err
	})
}

func starsHistoryDirection(refund bool) string {
	if refund {
		return "refund"
	}
	return "payment"
}

func (r *PaymentRouter) flagStarsHistoryReview(ctx context.Context, order starsHistoryOrder, refund, onlyPending bool) error {
	s := r.billing
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: order.tenant})
	insert := `INSERT INTO billing_stars_history_reviews(order_id,tenant_id,direction,updated_at)
		SELECT id,tenant_id,?,? FROM payment_orders WHERE tenant_id=? AND id=? AND (?=FALSE OR status='pending')`
	if s.dialect == database.DialectMySQL {
		insert += " ON DUPLICATE KEY UPDATE updated_at=VALUES(updated_at)"
	} else {
		insert += " ON CONFLICT(order_id,direction) DO UPDATE SET updated_at=excluded.updated_at"
	}
	_, err := s.scoped.ExecContext(ctx, insert, starsHistoryDirection(refund), s.nowFn().Unix(), order.tenant, order.order, onlyPending)
	return err
}

func clearStarsHistoryReview(ctx context.Context, tx *database.TenantTx, tid, order string, refund bool) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM billing_stars_history_reviews WHERE tenant_id=? AND order_id=? AND direction=?`,
		tid, order, starsHistoryDirection(refund))
	return err
}

func (r *PaymentRouter) retryStarsHistory(ctx context.Context, invoice string) error {
	p := r.starsCheckout()
	if p == nil {
		return ErrUnknownPaymentProvider
	}
	var eligible int
	err := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT 1 FROM billing_stars_history_reviews v
		JOIN billing_stars_checkouts c ON c.tenant_id=v.tenant_id AND c.order_id=v.order_id
		WHERE c.bot_id=? AND c.invoice_payload=? LIMIT 1`, p.botID, invoice).Scan(&eligible)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPaymentOrderNotFound
	}
	if err != nil {
		return err
	}
	_, err = r.billing.platform.Raw().ExecContext(ctx, `UPDATE billing_stars_history_cursors SET retry_requested=TRUE,
		next_at=CASE WHEN lease_id='' THEN 0 ELSE next_at END WHERE bot_id=?`, p.botID)
	return err
}
