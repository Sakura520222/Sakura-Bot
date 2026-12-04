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
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type StarsPreCheckout struct {
	ID             string
	From           struct{ ID int64 }
	InvoicePayload string `json:"invoice_payload"`
	Currency       string
	Total          int64 `json:"total_amount"`
}

type StarsReceipt struct {
	InvoicePayload string `json:"invoice_payload"`
	Currency       string
	Total          int64  `json:"total_amount"`
	ChargeID       string `json:"telegram_payment_charge_id"`
	Recurring      bool   `json:"is_recurring"`
}

func OwnStarsInvoice(payload string) bool { return starsInvoicePayload.MatchString(payload) }

func (r *PaymentRouter) starsTenant(ctx context.Context, bot int64, payload string) (string, error) {
	var tid string
	//nolint:tenantsql // A verified Bot receipt routes through its server-generated, unique invoice payload.
	err := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM billing_stars_checkouts WHERE bot_id=? AND invoice_payload=?`, bot, payload).Scan(&tid)
	return tid, err
}

func (r *PaymentRouter) AnswerStarsPreCheckout(ctx context.Context, bot int64, q StarsPreCheckout) error {
	p := r.starsCheckout()
	if p == nil || p.botID != bot || q.ID == "" || len(q.ID) > 512 {
		return ErrPaymentOrderMismatch
	}
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	approved, err := r.claimStarsPreCheckout(ctx, bot, q)
	if err != nil {
		return err
	}
	request := map[string]any{"pre_checkout_query_id": q.ID, "ok": approved}
	if !approved {
		request["error_message"] = "Sakura-Bot could not confirm this order. Return to Billing to start again."
	}
	var accepted bool
	err = p.api.CallMethodOnce(ctx, p.token, "answerPreCheckoutQuery", request, &accepted)
	var apiErr *tg.BotAPIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode == 400 {
		desc := strings.ToLower(apiErr.Description)
		if strings.Contains(desc, "query is too old") || strings.Contains(desc, "query_id_invalid") || strings.Contains(desc, "query id is invalid") {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if !accepted {
		return errors.New("Telegram 未确认 Stars 付款许可")
	}
	return nil
}

func (r *PaymentRouter) claimStarsPreCheckout(ctx context.Context, bot int64, q StarsPreCheckout) (bool, error) {
	if !OwnStarsInvoice(q.InvoicePayload) || q.From.ID <= 0 || q.Currency != "XTR" || q.Total < 1 || q.Total > 1_000_000 {
		return false, nil
	}
	tid, err := r.starsTenant(ctx, bot, q.InvoicePayload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	s := r.billing
	var approved bool
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		row, err := tx.QueryRowContext(ctx, `SELECT c.order_id,c.query_id,c.payer_id FROM billing_stars_checkouts c
			JOIN payment_orders o ON o.tenant_id=c.tenant_id AND o.id=c.order_id
			JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
			WHERE c.tenant_id=? AND c.bot_id=? AND c.invoice_payload=? AND c.checkout_url<>''
			AND o.provider='telegram_stars' AND o.external_order_id=c.invoice_payload
			AND o.currency='XTR' AND o.amount_micros=? AND o.credits_micros=0 AND o.status='pending'`+s.forUpdateSuffix(),
			tid, bot, q.InvoicePayload, q.Total*starsMicros)
		if err != nil {
			return err
		}
		var order, earlier string
		var payer int64
		if err = row.Scan(&order, &earlier, &payer); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if earlier != "" {
			approved = earlier == q.ID && payer == q.From.ID
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE billing_stars_checkouts SET query_id=?,payer_id=? WHERE tenant_id=? AND order_id=? AND query_id=''`, q.ID, q.From.ID, tid, order)
		approved = err == nil
		return err
	})
	return approved, err
}

func (r *PaymentRouter) RecordStarsReceipt(ctx context.Context, bot, buyer int64, receipt StarsReceipt, refund bool) error {
	p := r.starsCheckout()
	if p == nil || p.botID != bot || !OwnStarsInvoice(receipt.InvoicePayload) || receipt.Currency != "XTR" ||
		receipt.Total < 1 || receipt.Total > 1_000_000 || receipt.ChargeID == "" || len(receipt.ChargeID) > 512 || receipt.Recurring ||
		!refund && buyer <= 0 {
		return ErrPaymentOrderMismatch
	}
	tid, err := r.starsTenant(ctx, bot, receipt.InvoicePayload)
	if errors.Is(err, sql.ErrNoRows) {
		return r.recordMissingStarsReceipt(ctx, bot, receipt, refund)
	}
	if err != nil {
		return err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	s := r.billing
	amount := receipt.Total * starsMicros
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		closedAtColumn := "0"
		if s.dialect == database.DialectMySQL {
			if err := r.lockPaymentTenant(ctx, tx, tid, false); err != nil {
				return err
			}
			closedAtColumn = "o.retirement_closed_at"
		}
		row, err := tx.QueryRowContext(ctx, `SELECT o.id,o.status,c.payer_id,c.charge_id,c.refunded_charge_id,c.refund_micros,c.revision,`+closedAtColumn+`
			FROM payment_orders o JOIN billing_stars_checkouts c ON c.tenant_id=o.tenant_id AND c.order_id=o.id
			WHERE o.tenant_id=? AND o.provider='telegram_stars' AND o.external_order_id=? AND o.currency='XTR'
			AND o.amount_micros=? AND o.credits_micros=0 AND c.bot_id=? AND c.query_id<>''`+s.forUpdateSuffix(),
			tid, receipt.InvoicePayload, amount, bot)
		if err != nil {
			return err
		}
		var order, status string
		var payer, refunded, closedAt int64
		var charged, reverse sql.NullString
		var revision int
		if err = row.Scan(&order, &status, &payer, &charged, &reverse, &refunded, &revision, &closedAt); errors.Is(err, sql.ErrNoRows) {
			return ErrPaymentOrderMismatch
		} else if err != nil {
			return err
		}
		if payer <= 0 || (!refund || buyer > 0) && payer != buyer ||
			charged.Valid && charged.String != receipt.ChargeID || reverse.Valid && reverse.String != receipt.ChargeID {
			return ErrPaymentOrderMismatch
		}
		if !refund && closedAt > 0 && (status == "pending" || status == "failed") {
			_, err := r.retainLateRetirementPayment(ctx, tx, tid, order, p.Name(), receipt.InvoicePayload, receipt.Currency, amount)
			return err
		}
		if status != "pending" && status != "paid" {
			return ErrPaymentOrderMismatch
		}
		if refund {
			if !reverse.Valid {
				if _, err = tx.ExecContext(ctx, `UPDATE billing_stars_checkouts SET refunded_charge_id=? WHERE tenant_id=? AND order_id=?`, receipt.ChargeID, tid, order); err != nil {
					return err
				}
			}
			if status == "paid" && refunded == 0 {
				if !charged.Valid {
					return ErrPaymentOrderMismatch
				}
				if err = s.recordStarsRefund(ctx, tx, tid, order, receipt.ChargeID, amount, revision, "review"); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM billing_stars_history_refunds WHERE tenant_id=? AND bot_id=? AND receipt_key=?`,
				tid, bot, starsRefundKey(bot, receipt.ChargeID, payer, receipt.Total)); err != nil {
				return err
			}
			return clearStarsHistoryReview(ctx, tx, tid, order, true)
		}
		marker, err := tx.ExecContext(ctx, `DELETE FROM billing_stars_history_refunds WHERE tenant_id=? AND bot_id=? AND receipt_key=?`,
			tid, bot, starsRefundKey(bot, receipt.ChargeID, payer, receipt.Total))
		if err != nil {
			return err
		}
		matched, err := marker.RowsAffected()
		if err != nil {
			return err
		}
		if matched > 0 && !reverse.Valid {
			if _, err = tx.ExecContext(ctx, `UPDATE billing_stars_checkouts SET refunded_charge_id=? WHERE tenant_id=? AND order_id=?`, receipt.ChargeID, tid, order); err != nil {
				return err
			}
			reverse.Valid = true
		}
		if !charged.Valid {
			if _, err = tx.ExecContext(ctx, `UPDATE billing_stars_checkouts SET charge_id=? WHERE tenant_id=? AND order_id=?`, receipt.ChargeID, tid, order); err != nil {
				return err
			}
		}
		digest := sha256.Sum256([]byte(receipt.ChargeID))
		event := "stars-paid:" + hex.EncodeToString(digest[:])
		earlyRefund := reverse.Valid && status == "pending"
		if _, err = r.settleOrderInTx(ctx, tx, tid, p.Name(), receipt.InvoicePayload, event, amount, "XTR", "", earlyRefund); err != nil {
			return err
		}
		if earlyRefund {
			if err = s.recordStarsRefund(ctx, tx, tid, order, receipt.ChargeID, amount, revision, "ended"); err != nil {
				return err
			}
		} else if matched > 0 && refunded == 0 {
			if err = s.recordStarsRefund(ctx, tx, tid, order, receipt.ChargeID, amount, revision, "review"); err != nil {
				return err
			}
		}
		if earlyRefund || matched > 0 {
			if err := clearStarsHistoryReview(ctx, tx, tid, order, true); err != nil {
				return err
			}
		}
		return clearStarsHistoryReview(ctx, tx, tid, order, false)
	})
	if errors.Is(err, sql.ErrNoRows) {
		// The checkout can disappear after the live lookup, before the tenant
		// lock is acquired. Try the retained evidence without retrying settlement.
		return r.recordMissingStarsReceipt(ctx, bot, receipt, refund)
	}
	return err
}

func (r *PaymentRouter) recordMissingStarsReceipt(ctx context.Context, bot int64, receipt StarsReceipt, refund bool) error {
	matched, err := r.recordRetiredStarsReceipt(ctx, bot, receipt.InvoicePayload, receipt.ChargeID, receipt.Total, refund)
	if err != nil || matched {
		return err
	}
	return ErrPaymentOrderNotFound
}

func (r *PaymentRouter) recordRetiredStarsReceipt(ctx context.Context, bot int64, invoice, charge string, total int64, refund bool) (bool, error) {
	if r.billing.dialect != database.DialectMySQL || !r.HasStarsReceiver(bot) || charge == "" || len(charge) > 512 ||
		total < 1 || total > 1_000_000 || invoice != "" && !OwnStarsInvoice(invoice) {
		return false, nil
	}
	refs := []retiredPaymentReference{{Kind: "charge", ID: charge, BotID: bot}}
	if invoice != "" {
		refs = append(refs, retiredPaymentReference{Kind: "invoice", ID: invoice, BotID: bot})
	}
	// Bot API webhook replays and authenticated history report the same charge.
	// The direction is a separate event so a refund cannot suppress its payment.
	kind := "paid"
	if refund {
		kind = "refund"
	}
	return r.recordRetiredEvent(ctx, retiredPaymentEvent{
		Provider: PaymentProviderTelegramStars, Kind: kind, EventID: charge,
		Currency: "XTR", AmountMicros: total * starsMicros, References: refs,
	})
}

func (s *Service) recordStarsRefund(ctx context.Context, tx *database.TenantTx, tid, order, charge string, amount int64, revision int, state string) error {
	revision++
	if _, err := tx.ExecContext(ctx, `UPDATE billing_stars_checkouts SET refund_micros=?,revision=?,term_state=? WHERE tenant_id=? AND order_id=?`,
		amount, revision, state, tid, order); err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(charge))
	if _, err := tx.ExecContext(ctx, `INSERT INTO billing_payment_movements(id,tenant_id,order_id,revision,object_id,kind,amount_micros,wallet_change,created_at,reviewer,evidence)
		VALUES(?,?,?,?,?,'refund_debit',?,0,?,'','')`, database.NewUUIDv7Hex(), tid, order, revision, hex.EncodeToString(digest[:]), -amount, s.nowFn().Unix()); err != nil {
		return err
	}
	if err := s.pausePaymentsAfterLoss(ctx, tx, tid); err != nil {
		return err
	}
	return s.notice(ctx, tx, "refund_debit", order, fmt.Sprintf("reversal:%s:%d", order, revision), -amount)
}
