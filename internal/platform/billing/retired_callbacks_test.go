// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package billing

import (
	"crypto/sha256"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/retiredpayments"
)

func seedRetiredPaymentForTest(t *testing.T, r *PaymentRouter, provider, currency string, amount int64, wasPaid bool, refs ...retiredPaymentReference) string {
	t.Helper()
	keys, err := crypto.NewKeyRing("fixture", map[string][32]byte{
		"fixture": sha256.Sum256([]byte("sakura-retired-payment-test-key")),
	})
	if err != nil {
		t.Fatal(err)
	}
	r.UseRetiredPaymentKeys(keys)
	tx, err := r.billing.platform.Raw().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	receipt := database.NewUUIDv7Hex()
	record := retiredpayments.Snapshot{
		Receipt: receipt, OrderRef: retiredpayments.OrderReference(receipt, database.NewUUIDv7Hex()),
		Provider: provider, Currency: currency, AmountMicros: amount, WasPaid: wasPaid, References: refs,
	}
	if err := r.retired.Save(t.Context(), tx, record); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return receipt
}
