// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestWebPublicSearchPlanRechecksPayerOnCompatibilityRetry(t *testing.T) {
	pdb, service := openBillingTestDB(t)
	scope := tenant.DefaultSelfHostedContext("fixture-owner", "en-US")
	ctx := tenant.WithContext(t.Context(), scope)
	enabled := true
	if _, err := service.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	const balance = 100_000
	if _, _, err := service.CreditTopUp(ctx, balance, LedgerTypeTopUp, "seed", "", ""); err != nil {
		t.Fatal(err)
	}
	price := ModelPrice{Model: "plan-fixture", Provider: "platform", PriceVersion: "v1",
		InputMicrosPer1M: MicrosPerUSD, OutputMicrosPer1M: MicrosPerUSD, MinReserveMicros: DefaultMinReserveMicros}
	if err := service.PublishModelPrice(ctx, price); err != nil {
		t.Fatal(err)
	}
	var revoked atomic.Bool
	var dispatched atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || dispatched.Add(1) != 1 || !strings.Contains(string(body), `"stream_options"`) {
			t.Error("unexpected provider attempt after authorization changed")
		}
		revoked.Store(true)
		http.Error(w, `{"error":{"message":"unsupported stream_options"}}`, http.StatusBadRequest)
	}))
	defer provider.Close()
	payerChanged := errors.New("fixture payer role revoked")
	checks := 0
	verify := func(context.Context) error {
		checks++
		if revoked.Load() {
			return payerChanged
		}
		return nil
	}
	const key = "public-search:fixture-revoked"
	model := llm.AIConfig{BaseURL: provider.URL, Model: price.Model, APIKey: "fixture-platform"}
	req := CompletionRequest{Prompt: "query planning fixture", PriceVersion: price.PriceVersion}
	if _, err := service.CompleteWebPublicSearchPlan(ctx, nil, model, req, key, verify); !errors.Is(err, payerChanged) {
		t.Fatalf("expected payer denial from provider gate: %v", err)
	}
	account, err := service.GetAccount(ctx)
	if err != nil || checks != 2 || dispatched.Load() != 1 || account.AvailableBalanceMicros != balance || account.ReservedExposureMicros != 0 {
		t.Fatalf("revoked payer was dispatched again or charged: %d checks, %d sends, %+v, %v", checks, dispatched.Load(), account, err)
	}
	var state string
	if err := pdb.Raw().QueryRowContext(ctx, `SELECT c.state FROM billing_inference_calls c
		JOIN billing_exposures e ON e.tenant_id=c.tenant_id AND e.id=c.id WHERE c.tenant_id=? AND e.idempotency_key=?`,
		scope.TenantID, "completion:"+key).Scan(&state); err != nil || state != "voided" {
		t.Fatalf("original ledger key or terminal state changed: %s, %v", state, err)
	}
}
