package billing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
)

func verifyMySQLInference(t *testing.T, ctx context.Context, svc *Service) {
	t.Helper()
	p := ModelPrice{Provider: "platform", Model: "test-model", PriceVersion: "v1", InputMicrosPer1M: 1_000_000,
		OutputMicrosPer1M: 2_000_000, MinReserveMicros: 5_000}
	if err := svc.PublishModelPrice(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := svc.PublishModelPrice(ctx, p); err != nil {
		t.Fatal(err)
	}
	enabled := true
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	before, err := svc.GetAccount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var dispatched atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatched.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`)
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer up.Close()
	config := llm.AIConfig{APIKey: "fixture", BaseURL: up.URL, Model: p.Model}
	var wg sync.WaitGroup
	results := make(chan error, 12)
	for range cap(results) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.Complete(ctx, nil, config, CompletionRequest{Prompt: "prompt", PriceVersion: "v1"}, "race")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrCallAlreadyClaimed) {
			t.Fatal(err)
		}
	}
	balance, err := svc.GetAccount(ctx)
	if err != nil || winners != 1 || dispatched.Load() != 1 || balance.ReservedExposureMicros != 0 || balance.AvailableBalanceMicros != before.AvailableBalanceMicros-17 {
		t.Fatalf("winners=%d dispatched=%d before=%+v after=%+v err=%v", winners, dispatched.Load(), before, balance, err)
	}
}
