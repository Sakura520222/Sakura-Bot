// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package billing

import (
	"context"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/retiredpayments"
)

type retiredPaymentStore = retiredpayments.Store
type retiredPaymentReference = retiredpayments.Reference
type retiredPaymentEvent = retiredpayments.Event

func (r *PaymentRouter) UseRetiredPaymentKeys(keys *crypto.KeyRing) {
	if r != nil && r.billing != nil && r.billing.platform != nil {
		r.retired = retiredpayments.New(r.billing.platform.Raw(), keys)
	}
}

func (r *PaymentRouter) recordRetiredEvent(ctx context.Context, event retiredPaymentEvent) (bool, error) {
	if r.retired == nil {
		return false, nil
	}
	return r.retired.Record(ctx, event, r.billing.nowFn())
}
