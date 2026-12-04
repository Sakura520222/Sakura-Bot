// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	errPaddleAdjustmentPending = errors.New("Paddle 交易快照尚未包含已通知的调整")
	errPaddleSettlementPending = errors.New("Paddle 原付款尚待核销")
)

func paddleCashAdjustment(action string) bool {
	switch action {
	case "refund", "chargeback", "chargeback_reverse":
		return true
	default:
		return false
	}
}

type paddleAdjustmentSnapshot struct {
	Paid, Refund, Dispute int64
}

func (p *PaddleCheckout) readAdjustments(ctx context.Context, transaction, observedObject string, observedAt int64) (paddleAdjustmentSnapshot, error) {
	if !paddleTransactionID.MatchString(transaction) || !paddleAdjustmentID.MatchString(observedObject) {
		return paddleAdjustmentSnapshot{}, ErrPaymentOrderMismatch
	}
	var out struct {
		Data struct {
			ID, Status   string
			CurrencyCode string `json:"currency_code"`
			Details      struct {
				Totals struct {
					GrandTotal string `json:"grand_total"`
					Balance    string
				}
			}
			Adjustments []struct {
				ID, Action, Status string
				TransactionID      string    `json:"transaction_id"`
				CurrencyCode       string    `json:"currency_code"`
				UpdatedAt          time.Time `json:"updated_at"`
				Totals             struct {
					Total        string
					CurrencyCode string `json:"currency_code"`
				}
			}
		}
	}
	if err := p.request(ctx, http.MethodGet, "/transactions/"+transaction+"?include=adjustments", nil, &out); err != nil {
		return paddleAdjustmentSnapshot{}, err
	}
	t := out.Data
	if t.ID != transaction || t.CurrencyCode != "USD" {
		return paddleAdjustmentSnapshot{}, ErrPaymentOrderMismatch
	}
	if t.Status != "completed" {
		return paddleAdjustmentSnapshot{}, errPaddleSettlementPending
	}
	paid, err := strconv.ParseInt(t.Details.Totals.GrandTotal, 10, 64)
	if err != nil || t.Details.Totals.Balance != "0" || paid < 100 || paid > 1_000_000 {
		return paddleAdjustmentSnapshot{}, ErrPaymentOrderMismatch
	}
	var refunds, chargebacks, reversals int64
	var current bool
	seen := make(map[string]bool, len(t.Adjustments))
	for _, a := range t.Adjustments {
		if a.TransactionID != transaction || !paddleAdjustmentID.MatchString(a.ID) || seen[a.ID] {
			return paddleAdjustmentSnapshot{}, ErrPaymentOrderMismatch
		}
		seen[a.ID] = true
		if a.ID == observedObject && !a.UpdatedAt.IsZero() && a.UpdatedAt.UnixMicro() >= observedAt {
			current = true
		}
		if !paddleCashAdjustment(a.Action) || a.Status == "pending_approval" || a.Status == "rejected" {
			continue
		}
		cents, err := strconv.ParseInt(a.Totals.Total, 10, 64)
		if err != nil || cents < 0 || cents > paid || a.CurrencyCode != "USD" || a.Totals.CurrencyCode != "USD" {
			return paddleAdjustmentSnapshot{}, ErrPaymentOrderMismatch
		}
		switch {
		case a.Action == "refund" && a.Status == "approved":
			refunds += cents
		case a.Action == "chargeback" && (a.Status == "approved" || a.Status == "reversed"):
			// The original record stays in the history. The separate approved
			// reversal below offsets it once, including when both are visible.
			chargebacks += cents
		case a.Action == "chargeback_reverse" && a.Status == "approved":
			reversals += cents
		default:
			return paddleAdjustmentSnapshot{}, ErrPaymentOrderMismatch
		}
	}
	if !current {
		return paddleAdjustmentSnapshot{}, errPaddleAdjustmentPending
	}
	disputed := chargebacks - reversals
	if disputed < 0 || refunds+disputed > paid {
		return paddleAdjustmentSnapshot{}, ErrPaymentOrderMismatch
	}
	return paddleAdjustmentSnapshot{Paid: paid * 10_000, Refund: refunds * 10_000, Dispute: disputed * 10_000}, nil
}

func (r *PaymentRouter) enqueuePaddleAdjustment(ctx context.Context, ev *PaymentWebhookEvent) error {
	s := r.billing
	var tid, order string
	//nolint:tenantsql // The signed provider transaction resolves tenant scope through an existing native order.
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT o.tenant_id,o.id FROM payment_orders o
		JOIN billing_paddle_checkouts c ON c.tenant_id=o.tenant_id AND c.order_id=o.id AND c.transaction_id=o.external_order_id
		WHERE o.provider='paddle' AND o.external_order_id=?`, ev.ExternalOrderID).Scan(&tid, &order)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPaymentOrderNotFound
	}
	if err != nil {
		return err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	query := `INSERT INTO billing_paddle_adjustments(order_id,tenant_id,transaction_id,last_event,observed_object,observed_at_us,serial,state,next_at)
		VALUES(?,?,?,?,?,?,1,'pending',?)`
	if s.dialect == database.DialectMySQL {
		query += ` ON DUPLICATE KEY UPDATE
			observed_object=IF(VALUES(observed_at_us)>=observed_at_us,VALUES(observed_object),observed_object),
			observed_at_us=GREATEST(observed_at_us,VALUES(observed_at_us)),
			serial=serial+IF(last_event<>VALUES(last_event),1,0),
			next_at=IF(last_event<>VALUES(last_event) AND lease_id='',VALUES(next_at),next_at),
			state=IF(last_event<>VALUES(last_event),'pending',state),
			failures=IF(last_event<>VALUES(last_event),0,failures),last_event=VALUES(last_event)`
	} else {
		query += ` ON CONFLICT(order_id) DO UPDATE SET
			observed_object=CASE WHEN excluded.observed_at_us>=observed_at_us THEN excluded.observed_object ELSE observed_object END,
			observed_at_us=MAX(observed_at_us,excluded.observed_at_us),
			serial=serial+1,next_at=CASE WHEN lease_id='' THEN excluded.next_at ELSE next_at END,
			state='pending',failures=0,last_event=excluded.last_event WHERE excluded.last_event<>last_event`
	}
	_, err = s.scoped.ExecContext(ctx, query, order, tid, ev.ExternalOrderID, ev.ExternalEventID, ev.adjustmentID, ev.adjustmentAt, s.nowFn().Unix())
	return err
}

func (r *PaymentRouter) reconcilePaddleAdjustment(ctx context.Context, p *PaddleCheckout, transaction string) error {
	s := r.billing
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	now := s.nowFn().Unix()
	lease := database.NewUUIDv7Hex()
	claim, err := s.scoped.ExecContext(ctx, `UPDATE billing_paddle_adjustments SET lease_id=?,next_at=?
		WHERE tenant_id=? AND transaction_id=? AND state='pending' AND next_at<=?`, lease, now+90, tid, transaction, now)
	if err != nil {
		return err
	}
	if taken, err := claim.RowsAffected(); err != nil || taken == 0 {
		return err
	}
	row, err := s.scoped.QueryRowContext(ctx, `SELECT observed_object,observed_at_us,serial,failures FROM billing_paddle_adjustments
		WHERE tenant_id=? AND transaction_id=? AND lease_id=?`, tid, transaction, lease)
	if err != nil {
		return err
	}
	var object string
	var observedAt int64
	var serial, failures int
	if err = row.Scan(&object, &observedAt, &serial, &failures); err != nil {
		return err
	}
	snapshot, err := p.readAdjustments(ctx, transaction, object, observedAt)
	if err == nil {
		err = r.applyPaddleAdjustment(ctx, tid, transaction, lease, serial, snapshot)
	}
	if err == nil {
		return nil
	}
	state := "pending"
	if failures >= 5 || errors.Is(err, ErrPaymentOrderMismatch) {
		state = "review"
	}
	record, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	delay := int64(30 << min(failures, 7))
	_, save := s.scoped.ExecContext(record, `UPDATE billing_paddle_adjustments SET lease_id='',
		next_at=CASE WHEN serial=? THEN ? ELSE ? END,
		failures=CASE WHEN serial=? THEN failures+1 ELSE failures END,
		state=CASE WHEN serial=? THEN ? ELSE 'pending' END WHERE tenant_id=? AND transaction_id=? AND lease_id=?`,
		serial, now+delay, now, serial, serial, state, tid, transaction, lease)
	return errors.Join(err, save)
}

func (r *PaymentRouter) applyPaddleAdjustment(ctx context.Context, tid, transaction, lease string, serial int, snapshot paddleAdjustmentSnapshot) error {
	s := r.billing
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		row, err := tx.QueryRowContext(ctx, `SELECT a.order_id,a.serial,a.refund_micros,a.dispute_micros,a.revision,a.term_state,o.amount_micros,o.credits_micros,o.currency,o.status
			FROM billing_paddle_adjustments a JOIN payment_orders o ON o.tenant_id=a.tenant_id AND o.id=a.order_id
			WHERE a.tenant_id=? AND a.transaction_id=? AND a.lease_id=? AND a.state='pending'
			AND o.provider='paddle' AND o.external_order_id=a.transaction_id`+s.forUpdateSuffix(), tid, transaction, lease)
		if err != nil {
			return err
		}
		var order, term, currency, status string
		var current, revision int
		var refund, dispute, amount, credits int64
		err = row.Scan(&order, &current, &refund, &dispute, &revision, &term, &amount, &credits, &currency, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now := s.nowFn().Unix()
		if current != serial {
			_, err = tx.ExecContext(ctx, `UPDATE billing_paddle_adjustments SET lease_id='',next_at=? WHERE tenant_id=? AND transaction_id=? AND lease_id=?`, now, tid, transaction, lease)
			return err
		}
		if currency != "USD" || credits != 0 || snapshot.Paid != amount || snapshot.Refund+snapshot.Dispute > amount {
			return ErrPaymentOrderMismatch
		}
		if status != "paid" {
			return errPaddleSettlementPending
		}
		before, after := refund+dispute, snapshot.Refund+snapshot.Dispute
		for _, movement := range []struct {
			kind       string
			old, fresh int64
		}{{"refund", refund, snapshot.Refund}, {"dispute", dispute, snapshot.Dispute}} {
			if movement.old == movement.fresh {
				continue
			}
			revision++
			kind := movement.kind + "_debit"
			if movement.fresh < movement.old {
				kind = movement.kind + "_credit"
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO billing_payment_movements(id,tenant_id,order_id,revision,object_id,kind,amount_micros,wallet_change,created_at,reviewer,evidence)
				VALUES(?,?,?,?,?,?,?,0,?,'','')`, database.NewUUIDv7Hex(), tid, order, revision, transaction, kind, movement.old-movement.fresh, now); err != nil {
				return err
			}
			if err = s.notice(ctx, tx, kind, order, fmt.Sprintf("reversal:%s:%d", order, revision), movement.old-movement.fresh); err != nil {
				return err
			}
		}
		if term != "ended" && before != after {
			term = ""
			if after > 0 {
				term = "review"
			}
		}
		if after > before {
			if err = s.pausePaymentsAfterLoss(ctx, tx, tid); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE billing_paddle_adjustments SET refund_micros=?,dispute_micros=?,revision=?,term_state=?,
			state='done',lease_id='',next_at=0,failures=0 WHERE tenant_id=? AND transaction_id=? AND lease_id=?`,
			snapshot.Refund, snapshot.Dispute, revision, term, tid, transaction, lease)
		return err
	})
}
