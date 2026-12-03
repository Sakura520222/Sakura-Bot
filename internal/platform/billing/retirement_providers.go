// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

type retirementCheckoutResult struct {
	paid         bool
	closedUnpaid bool
	intentID     string
}

func retirementCents(amountMicros int64, currency string) (int64, error) {
	if amountMicros <= 0 || amountMicros%10_000 != 0 || !strings.EqualFold(currency, "USD") {
		return 0, ErrPaymentOrderMismatch
	}
	return amountMicros / 10_000, nil
}

type retirementStripeSession struct {
	ID, Mode, Currency, Status string
	AmountTotal                int64     `json:"amount_total"`
	PaymentStatus              string    `json:"payment_status"`
	PaymentIntent              stripeRef `json:"payment_intent"`
}

func (s retirementStripeSession) matches(id string, cents int64) bool {
	return s.ID == id && s.Mode == "payment" && s.Currency == "usd" && s.AmountTotal == cents &&
		(s.PaymentIntent == "" || validStripeID(string(s.PaymentIntent), "pi_"))
}

func (p *StripeCheckout) retirementCheckout(ctx context.Context, externalID string, amountMicros int64, currency string) (retirementCheckoutResult, error) {
	cents, err := retirementCents(amountMicros, currency)
	if err != nil || !validStripeID(externalID, "cs_") {
		return retirementCheckoutResult{}, ErrPaymentOrderMismatch
	}
	path := "checkout/sessions/" + externalID
	var session retirementStripeSession
	if err := p.api(ctx, http.MethodGet, path, "", nil, &session); err != nil {
		return retirementCheckoutResult{}, err
	}
	if !session.matches(externalID, cents) {
		return retirementCheckoutResult{}, ErrPaymentOrderMismatch
	}
	if session.Status == "open" && session.PaymentStatus == "unpaid" {
		var closed retirementStripeSession
		if err := p.api(ctx, http.MethodPost, path+"/expire", "sakura-retirement-expire-"+externalID, nil, &closed); err != nil {
			var status stripeHTTPError
			if !errors.As(err, &status) || (status != http.StatusBadRequest && status != http.StatusConflict) {
				return retirementCheckoutResult{}, err
			}
			// The checkout can complete or expire between the two requests.
			if err := p.api(ctx, http.MethodGet, path, "", nil, &closed); err != nil {
				return retirementCheckoutResult{}, err
			}
		}
		if !closed.matches(externalID, cents) {
			return retirementCheckoutResult{}, ErrPaymentOrderMismatch
		}
		session = closed
	}
	intentID := string(session.PaymentIntent)
	if session.Status == "complete" && session.PaymentStatus == "paid" && intentID != "" {
		return retirementCheckoutResult{paid: true, intentID: intentID}, nil
	}
	if session.Status != "expired" || session.PaymentStatus != "unpaid" {
		return retirementCheckoutResult{}, nil
	}
	if intentID != "" {
		var intent struct {
			ID, Status, Currency string
			Amount               int64
			Received             *int64 `json:"amount_received"`
		}
		if err := p.api(ctx, http.MethodGet, "payment_intents/"+intentID, "", nil, &intent); err != nil {
			return retirementCheckoutResult{}, err
		}
		if intent.ID != intentID || intent.Currency != "usd" || intent.Amount != cents {
			return retirementCheckoutResult{}, ErrPaymentOrderMismatch
		}
		if intent.Status != "canceled" || intent.Received == nil || *intent.Received != 0 {
			return retirementCheckoutResult{}, nil
		}
	}
	return retirementCheckoutResult{closedUnpaid: true}, nil
}

type retirementPaddleTransaction struct {
	ID, Status     string
	Currency       string `json:"currency_code"`
	CollectionMode string `json:"collection_mode"`
	Details        struct {
		Totals struct {
			GrandTotal string `json:"grand_total"`
			Balance    string
		}
	}
	Payments []struct {
		Status     string
		CapturedAt *string `json:"captured_at"`
	}
}

func (t retirementPaddleTransaction) matches(id string, cents int64) bool {
	amount, err := strconv.ParseInt(t.Details.Totals.GrandTotal, 10, 64)
	return err == nil && t.ID == id && t.Currency == "USD" && amount == cents
}

func (t retirementPaddleTransaction) hasNoLivePayments() bool {
	if t.Payments == nil {
		return false
	}
	for _, payment := range t.Payments {
		if payment.CapturedAt != nil {
			return false
		}
		switch payment.Status {
		case "canceled", "dropped", "error":
		default:
			return false
		}
	}
	return true
}

func (p *PaddleCheckout) retirementCheckout(ctx context.Context, externalID string, amountMicros int64, currency string) (retirementCheckoutResult, error) {
	cents, err := retirementCents(amountMicros, currency)
	if err != nil || !paddleTransactionID.MatchString(externalID) {
		return retirementCheckoutResult{}, ErrPaymentOrderMismatch
	}
	path := "/transactions/" + externalID
	var response struct{ Data retirementPaddleTransaction }
	if err := p.request(ctx, http.MethodGet, path, nil, &response); err != nil {
		return retirementCheckoutResult{}, err
	}
	transaction := response.Data
	if !transaction.matches(externalID, cents) {
		return retirementCheckoutResult{}, ErrPaymentOrderMismatch
	}
	if (transaction.Status == "draft" || transaction.Status == "ready") && transaction.CollectionMode == "automatic" && transaction.hasNoLivePayments() {
		var closed struct{ Data retirementPaddleTransaction }
		if err := p.request(ctx, http.MethodPatch, path, strings.NewReader(`{"status":"canceled"}`), &closed); err != nil {
			// A later read must resolve an ambiguous cancellation or payment race.
			return retirementCheckoutResult{}, err
		}
		transaction = closed.Data
		if !transaction.matches(externalID, cents) {
			return retirementCheckoutResult{}, ErrPaymentOrderMismatch
		}
	}
	if transaction.Status == "completed" && transaction.Details.Totals.Balance == "0" {
		return retirementCheckoutResult{paid: true}, nil
	}
	if transaction.Status == "canceled" && transaction.hasNoLivePayments() {
		return retirementCheckoutResult{closedUnpaid: true}, nil
	}
	return retirementCheckoutResult{}, nil
}
