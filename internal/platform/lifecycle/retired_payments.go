// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package lifecycle

import (
	"context"
	"database/sql"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/retiredpayments"
)

func (s *Service) archivePaymentRefs(ctx context.Context, tx *sql.Tx, j eraseJob) error {
	rows, err := tx.QueryContext(ctx, `SELECT o.id,o.provider,o.external_order_id,o.currency,o.amount_micros,o.status,
		COALESCE(l.intent_id,''),COALESCE(c.bot_id,0),COALESCE(c.invoice_payload,''),
		COALESCE(c.charge_id,''),COALESCE(c.refunded_charge_id,'')
		FROM payment_orders o
		LEFT JOIN billing_stripe_links l ON l.tenant_id=o.tenant_id AND l.order_id=o.id AND o.provider='stripe'
		LEFT JOIN billing_stars_checkouts c ON c.tenant_id=o.tenant_id AND c.order_id=o.id
			AND o.provider='telegram_stars' AND c.query_id<>''
		WHERE o.tenant_id=? AND o.amount_micros>0 AND o.provider IN ('stripe','paddle','telegram_stars')
		ORDER BY o.id`, j.tid)
	if err != nil {
		return err
	}
	defer rows.Close()
	var payments []retiredpayments.Snapshot
	for rows.Next() {
		var payment retiredpayments.Snapshot
		var id, external, status, intent, invoice, charge, refundedCharge string
		var bot int64
		if err := rows.Scan(&id, &payment.Provider, &external, &payment.Currency, &payment.AmountMicros,
			&status, &intent, &bot, &invoice, &charge, &refundedCharge); err != nil {
			return err
		}
		payment.Receipt = j.receipt
		payment.OrderRef = retiredpayments.OrderReference(j.receipt, id)
		payment.WasPaid = status == "paid" || status == "refunded"
		switch payment.Provider {
		case "stripe":
			switch {
			case strings.HasPrefix(external, "cs_"):
				payment.References = append(payment.References, retiredpayments.Reference{Kind: "session", ID: external})
			case strings.HasPrefix(external, "pi_"):
				payment.References = append(payment.References, retiredpayments.Reference{Kind: "intent", ID: external})
			case len(external) == 64 && strings.Trim(external, "0123456789abcdef") == "":
				payment.References = append(payment.References, retiredpayments.Reference{Kind: "relay_order", ID: external})
			}
			if strings.HasPrefix(intent, "pi_") {
				payment.References = append(payment.References, retiredpayments.Reference{Kind: "intent", ID: intent})
			}
		case "paddle":
			if strings.HasPrefix(external, "txn_") {
				payment.References = []retiredpayments.Reference{{Kind: "transaction", ID: external}}
			}
		case "telegram_stars":
			if bot > 0 && invoice == external && invoice != "" {
				payment.References = []retiredpayments.Reference{
					{Kind: "invoice", ID: invoice, BotID: bot},
					{Kind: "charge", ID: charge, BotID: bot},
					{Kind: "charge", ID: refundedCharge, BotID: bot},
				}
			}
		}
		if len(payment.References) > 0 {
			payments = append(payments, payment)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, payment := range payments {
		if err := s.retired.Save(ctx, tx, payment); err != nil {
			return err
		}
	}
	return nil
}
