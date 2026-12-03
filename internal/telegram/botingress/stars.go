// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (r *Runtime) UseStarsPayments(payments *billing.PaymentRouter) {
	if r.account == "main" && payments != nil && payments.HasStarsReceiver(r.botID) {
		r.stars = payments
	}
}

func (r *Runtime) acceptStars(ctx context.Context, account string, updateID int64, u update) (bool, error) {
	if r.stars == nil {
		return false, nil
	}
	var payment, refund *billing.StarsReceipt
	var support bool
	var buyer int64
	if m := u.Message; m != nil {
		payment, refund = m.SuccessfulPayment, m.RefundedPayment
		if m.Chat.Type == "private" {
			buyer = m.Chat.ID
			command := strings.Fields(m.Text)
			support = m.From != nil && !m.From.Bot && m.From.ID == buyer && buyer > 0 &&
				len(command) > 0 && strings.SplitN(command[0], "@", 2)[0] == "/paysupport" && r.stars.StarsSupport(r.botID) != ""
		}
	}
	check := u.PreCheckout
	if (check == nil || !billing.OwnStarsInvoice(check.InvoicePayload)) &&
		(payment == nil || !billing.OwnStarsInvoice(payment.InvoicePayload)) &&
		(refund == nil || !billing.OwnStarsInvoice(refund.InvoicePayload)) && !support {
		return false, nil
	}
	if r.original != nil {
		var mode string
		var groupReceipt bool
		//nolint:tenantsql // The immutable Bot-wide receipt supplies only the public update's peer category.
		if err := r.db.Raw().QueryRowContext(ctx, `SELECT mode,EXISTS(
			SELECT 1 FROM original_main_updates WHERE bot_id=? AND update_id=? AND chat_id<0)
			FROM main_bot_transport WHERE bot_id=?`, r.botID, updateID, r.botID).Scan(&mode, &groupReceipt); err != nil {
			return true, err
		}
		if mode != "webhook" {
			return true, originalwebhook.ErrWebhookInactive
		}
		if groupReceipt {
			return true, r.enqueueTask(ctx, account, updateID, "", "", task{})
		}
	}
	switch {
	case check != nil && billing.OwnStarsInvoice(check.InvoicePayload):
		return true, r.stars.AnswerStarsPreCheckout(ctx, r.botID, *check)
	case payment != nil && billing.OwnStarsInvoice(payment.InvoicePayload):
		return true, r.stars.RecordStarsReceipt(ctx, r.botID, buyer, *payment, false)
	case refund != nil && billing.OwnStarsInvoice(refund.InvoicePayload):
		return true, r.stars.RecordStarsReceipt(ctx, r.botID, 0, *refund, true)
	default:
		return true, r.enqueueTask(ctx, account, updateID, "payment_support", "", task{User: buyer, ChatID: buyer})
	}
}

func (r *Runtime) sendStarsSupport(ctx context.Context, e entry) error {
	if r.stars == nil {
		return r.finish(ctx, e, "invalid")
	}
	text := r.stars.StarsSupport(r.botID)
	if e.body.User <= 0 || text == "" {
		return r.finish(ctx, e, "invalid")
	}
	return r.sendInteractiveReply(ctx, e, e.body.User, tg.DirectSendMessageParams{ChatID: e.body.User, Text: text})
}
