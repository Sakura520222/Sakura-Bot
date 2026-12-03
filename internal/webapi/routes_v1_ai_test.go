package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestTenantAICompletionHTTP(t *testing.T) {
	const longPrefix = "long-prompt-fixture"
	const longInputTokens, longOutputTokens = 30_000, 32_000
	longPrompt := longPrefix + "\n" + strings.Repeat("逐条核对账单 α\n", 8_192) + "提示词结束"
	longChunks := []string{
		"first\n" + strings.Repeat("明细一\n", 4_096),
		"second\n" + strings.Repeat("明细二\n", 4_096),
		"third\n" + strings.Repeat("明细三\n", 4_096) + "输出结束",
	}
	var count atomic.Int32
	sent := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer fixture" || strings.Contains(string(raw), "max_tokens") {
			t.Error("unexpected upstream path, authentication or output limit")
		}
		if strings.Contains(string(raw), longPrefix) {
			var input struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
				MaxCompletionTokens json.RawMessage `json:"max_completion_tokens"`
			}
			if err := json.Unmarshal(raw, &input); err != nil || len(input.Messages) != 1 || input.Messages[0].Role != "user" || input.Messages[0].Content != longPrompt || input.MaxCompletionTokens != nil {
				t.Error("upstream did not receive the full long prompt without an output limit")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, chunk := range longChunks {
				delta, _ := json.Marshal(chunk)
				fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"content":%s}}]}`+"\n\n", delta)
				w.(http.Flusher).Flush()
			}
			fmt.Fprintf(w, `data: {"choices":[{"index":0,"finish_reason":"length","delta":{}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`+"\n\n", longInputTokens, longOutputTokens, longInputTokens+longOutputTokens)
			fmt.Fprintln(w, "data: [DONE]")
			return
		}
		if strings.Contains(string(raw), "hold") {
			close(sent)
			<-resume
		}
		if strings.Contains(string(raw), "reject") {
			w.WriteHeader(400)
			return
		}
		if strings.Contains(string(raw), "unconfirmed") {
			if !inferenceID.MatchString(r.Header.Get("X-Client-Request-Id")) {
				t.Error("missing provider correlation ID")
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}`)
		if strings.Contains(string(raw), "break") {
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"finish_reason":"stop","delta":{}}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`)
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer up.Close()
	defer release()
	s, _ := openP2BillingServer(t, netpolicy.DeployModeSelfHosted)
	s.deps.Config = newTestConfigWithEnv(t, "TELEGRAM_BOT_TOKEN=123456:tok\nSESSION_SIGNING_KEY=p2-sign\nSAKURA_PLATFORM_AI_MODEL=example\nSAKURA_PLATFORM_AI_API_KEY=fixture\nSAKURA_PLATFORM_AI_BASE_URL="+up.URL+"/v1\n")
	cookies := saasOwnerCookies(t, s, "123456:tok")
	request := func(path, key, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Idempotency-Key", key)
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	check := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("expected %d, got %d: %s", status, w.Code, w.Body.String())
		}
	}
	const route = "/api/v1/ai/completions"
	const example = `{"prompt":"ping"}`
	check(request(route, "a", example), 503) // unpriced models must not dispatch.
	const price = `{"model":"example","price_version":"v1","input_micros_per_1m":1000000,"output_micros_per_1m":2000000,"min_reserve_micros":5000}`
	check(request("/api/v1/admin/model-prices", "", price), 200)
	check(request("/api/v1/admin/model-prices", "", price), 200)
	check(request("/api/v1/admin/model-prices", "", strings.Replace(price, "2000000", "3000000", 1)), 409)
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/model-prices", nil)
	for _, cookie := range cookies {
		listReq.AddCookie(cookie)
	}
	priceList := httptest.NewRecorder()
	s.ServeHTTP(priceList, listReq)
	check(priceList, 200)
	var list struct {
		Data struct {
			Configured string               `json:"configured_model"`
			Items      []billing.ModelPrice `json:"items"`
		}
	}
	if err := json.Unmarshal(priceList.Body.Bytes(), &list); err != nil || list.Data.Configured != "example" || len(list.Data.Items) != 1 ||
		strings.Contains(priceList.Body.String(), "fixture") || strings.Contains(priceList.Body.String(), "tenant_id") {
		t.Fatalf("unexpected platform price metadata: %s", priceList.Body.String())
	}
	initialPrice := list.Data.Items[0].PriceVersion
	if !inferenceID.MatchString(initialPrice) || initialPrice == "v1" {
		t.Fatal("the supplied compatibility key became the stored price version")
	}
	nonOwner := tenant.WithContext(context.Background(), tenant.Context{TenantID: "tenant", ActorID: "member", Roles: []string{tenant.RoleTenantOwner}})
	nonOwner = ContextWithUser(nonOwner, WebUIUser{UserID: "member"})
	for _, handler := range []http.HandlerFunc{s.handleV1PublishedPrices, s.handleV1PublishPrice, s.handleInferenceReviews, s.handleInferenceDecision} {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest("POST", "/", strings.NewReader(price)).WithContext(nonOwner))
		check(w, 403)
	}
	check(request(route, "stale", `{"prompt":"ping","model":"example","price_version":"old"}`), 409)
	check(request(route, "", example), 400)
	check(request(route, "a", example), 403)
	ctx := tenant.WithContext(context.Background(), tenant.DefaultSelfHostedContext("user", "en-US"))
	enabled := true
	if _, err := s.billingSvc.UpdateAccountSettings(ctx, billing.AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	check(request(route, "a", example), 402)
	if _, _, err := s.billingSvc.CreditTopUp(ctx, 10000, billing.LedgerTypeTopUp, "seed", "", ""); err != nil {
		t.Fatal(err)
	}
	if count.Load() != 0 {
		t.Fatal("provider called before admission")
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- request(route, "one", `{"prompt":"hold"}`) }()
	select {
	case <-sent:
	case w := <-first:
		t.Fatalf("request ended before dispatch: %s", w.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("provider not reached")
	}
	const newPrice = `{"model":"example","input_micros_per_1m":3000000,"output_micros_per_1m":2000000,"min_reserve_micros":5000}`
	check(request("/api/v1/admin/model-prices", "change-after-admission", newPrice), 200)
	replay := request(route, "one", example)
	release()
	check(replay, 409)
	w := <-first
	check(w, 200)
	if !strings.Contains(w.Body.String(), `"total_cost_micros":16`) || !strings.Contains(w.Body.String(), `"content":"answer"`) {
		t.Fatal(w.Body.String())
	}
	check(request(route, "one", example), 409)
	check(request(route, "broken", `{"prompt":"break"}`), 502)
	check(request(route, "rejected", `{"prompt":"reject"}`), 502)
	cred, err := s.byokStore.SaveCredential(ctx, "Local", "openai", up.URL+"/v1", "fixture", 12000)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(billing.CompletionRequest{CredentialID: cred.ID, Model: "private", Prompt: "byok"})
	check(request(route, "byok", string(body)), 200)
	check(request(route, "byok", string(body)), 409)
	foreign := tenant.WithContext(context.Background(), tenant.Context{TenantID: "other-tenant", ActorID: "other"})
	if _, err = s.billingSvc.Complete(foreign, s.byokStore, llm.AIConfig{}, billing.CompletionRequest{CredentialID: cred.ID, Model: "private", Prompt: "byok"}, "byok"); err != billing.ErrBYOKNotFound {
		t.Fatal(err)
	}
	if count.Load() != 4 {
		t.Fatalf("upstream count %d", count.Load())
	}
	rows, err := s.billingSvc.ListUsageRecords(ctx, 20)
	if err != nil || len(rows) != 3 {
		t.Fatalf("usage records %+v, %v", rows, err)
	}
	if rows[0].BillingMode != "byok" || rows[0].TotalCostMicros != 0 || rows[1].UsageSource != llm.UsageSourceEstimated || rows[1].TotalCostMicros <= 0 ||
		rows[2].PriceVersion != initialPrice || rows[1].PriceVersion == initialPrice || rows[2].CommunityID != "" {
		t.Fatalf("unexpected ledger usage %+v", rows)
	}
	acc, err := s.billingSvc.GetAccount(ctx)
	if err != nil || acc.ReservedExposureMicros != 0 || acc.AvailableBalanceMicros != 10000-16-rows[1].TotalCostMicros {
		t.Fatalf("account %+v, %v", acc, err)
	}
	uncertain := request(route, "uncertain", `{"prompt":"unconfirmed"}`)
	check(uncertain, 502)
	if !strings.Contains(uncertain.Body.String(), "INFERENCE_AWAITING_REVIEW") {
		t.Fatal(uncertain.Body.String())
	}
	qReq := httptest.NewRequest("GET", "/api/v1/admin/inference-reviews", nil)
	for _, c := range cookies {
		qReq.AddCookie(c)
	}
	q := httptest.NewRecorder()
	s.ServeHTTP(q, qReq)
	check(q, 200)
	var queue struct {
		Data struct {
			Items []billing.InferenceReview `json:"items"`
		}
	}
	if err := json.Unmarshal(q.Body.Bytes(), &queue); err != nil || len(queue.Data.Items) != 1 || strings.Contains(q.Body.String(), "unconfirmed") {
		t.Fatal(q.Body.String(), err)
	}
	decisionPath := "/api/v1/admin/inference-reviews/" + queue.Data.Items[0].ID
	check(request(decisionPath, "", `{"action":"settle","usage":{"input_tokens":10}}`), 400)
	const decision = `{"action":"settle","evidence_ref":"invoice/2026/1","usage":{"input_tokens":10,"output_tokens":5}}`
	check(request(decisionPath, "", decision), 200)
	check(request(decisionPath, "", decision), 200)
	check(request(decisionPath, "", `{"action":"waive","evidence_ref":"different"}`), 409)
	check(request(route, "uncertain", example), 409)
	after, err := s.billingSvc.GetAccount(ctx)
	if err != nil || after.AvailableBalanceMicros != acc.AvailableBalanceMicros-40 || after.ReservedExposureMicros != 0 || count.Load() != 5 {
		t.Fatal(after, err)
	}

	const longKey = "long-stream"
	const longCredit = 2_000_000
	const longCost = longInputTokens*3 + longOutputTokens*2
	if _, _, err = s.billingSvc.CreditTopUp(ctx, longCredit, billing.LedgerTypeTopUp, "long-stream-seed", "", ""); err != nil {
		t.Fatal(err)
	}
	longBody, err := json.Marshal(billing.CompletionRequest{Prompt: longPrompt})
	if err != nil {
		t.Fatal(err)
	}
	longResponse := request(route, longKey, string(longBody))
	if longResponse.Code != http.StatusOK {
		t.Fatalf("long completion returned HTTP %d", longResponse.Code)
	}
	var longResult struct{ Data billing.Completion }
	if err := json.Unmarshal(longResponse.Body.Bytes(), &longResult); err != nil || longResult.Data.Content != strings.Join(longChunks, "") {
		t.Fatalf("long completion lost bytes: received %d bytes, decode error %v", len(longResult.Data.Content), err)
	}
	if longResult.Data.FinishReason != "length" {
		t.Fatalf("unexpected long completion finish reason: %q", longResult.Data.FinishReason)
	}
	if longResult.Data.Settlement == nil || longResult.Data.Settlement.TotalCostMicros != longCost {
		t.Fatalf("unexpected long completion settlement: %+v", longResult.Data.Settlement)
	}
	check(request(route, longKey, string(longBody)), http.StatusConflict)
	rows, err = s.billingSvc.ListUsageRecords(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	matched := 0
	for _, row := range rows {
		if row.IdempotencyKey != "completion:"+longKey {
			continue
		}
		matched++
		if row.InputTokens != longInputTokens || row.OutputTokens != longOutputTokens || row.TotalCostMicros != longCost || row.UsageSource != llm.UsageSourceProvider {
			t.Fatalf("unexpected long completion usage: %+v", row)
		}
	}
	finalAccount, err := s.billingSvc.GetAccount(ctx)
	if err != nil || finalAccount.AvailableBalanceMicros != after.AvailableBalanceMicros+longCredit-longCost || finalAccount.ReservedExposureMicros != 0 || matched != 1 || count.Load() != 6 {
		t.Fatalf("long completion did not settle exactly once: account=%+v usage_count=%d upstream_count=%d err=%v", finalAccount, matched, count.Load(), err)
	}
}

func TestTenantAISettlesAfterRequesterDisconnects(t *testing.T) {
	for _, beforeHeaders := range []bool{false, true} {
		t.Run(fmt.Sprint("beforeHeaders=", beforeHeaders), func(t *testing.T) {
			dispatched := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if !beforeHeaders {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"first"}}]}`)
					w.(http.Flusher).Flush()
				}
				close(dispatched)
				<-r.Context().Done()
			}))
			defer up.Close()
			s, _ := openP2BillingServer(t, netpolicy.DeployModeSelfHosted)
			ctx := tenant.WithContext(context.Background(), tenant.DefaultSelfHostedContext("owner", "en-US"))
			enabled := true
			if _, err := s.billingSvc.UpdateAccountSettings(ctx, billing.AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
				t.Fatal(err)
			}
			cred, err := s.byokStore.SaveCredential(ctx, "fixture", "openai", up.URL, "secret", 4096)
			if err != nil {
				t.Fatal(err)
			}
			reqCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				_, err := s.billingSvc.Complete(reqCtx, s.byokStore, llm.AIConfig{}, billing.CompletionRequest{Prompt: "question", Model: "m", CredentialID: cred.ID}, "disconnect")
				done <- err
			}()
			select {
			case <-dispatched:
				cancel()
			case err := <-done:
				cancel()
				t.Fatalf("provider was not reached: %v", err)
			case <-time.After(10 * time.Second):
				cancel()
				t.Fatal("timed out waiting for dispatch")
			}
			outcome := <-done
			if outcome == billing.ErrAwaitingReview {
				reviews, err := s.billingSvc.Reviews(ctx, "")
				if err != nil || len(reviews) != 1 || reviews[0].BillingMode != "byok" || reviews[0].Model != "" {
					t.Fatalf("review queue %+v, %v", reviews, err)
				}
				records, err := s.billingSvc.ListUsageRecords(ctx, 10)
				if err != nil || len(records) != 0 {
					t.Fatalf("unconfirmed canceled request was billed: %+v %v", records, err)
				}
				return
			}
			if beforeHeaders || outcome != billing.ErrInferenceProvider {
				t.Errorf("unexpected outcome %v", outcome)
			}
			records, err := s.billingSvc.ListUsageRecords(ctx, 10)
			if err != nil || len(records) != 1 || records[0].UsageSource != llm.UsageSourceEstimated || records[0].InputTokens == 0 || records[0].TotalCostMicros != 0 {
				t.Fatalf("canceled request records %+v, %v", records, err)
			}
		})
	}
}
