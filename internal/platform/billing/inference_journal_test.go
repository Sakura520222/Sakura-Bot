package billing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestChannelResultCheckpointPreservesAdmissionAndRecovery(t *testing.T) {
	pdb, svc := openBillingTestDB(t)
	tc := tenant.DefaultSelfHostedContext("fixture-owner", "en-US")
	ctx := tenant.WithContext(t.Context(), tc)
	chat := tenant.ManagedChat{ID: "fixture-channel", TenantID: tc.TenantID, CommunityID: tc.CommunityID, ChatType: tenant.ChatTypeChannel, Enabled: true}
	enabled := true
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	const initial int64 = 100_000
	if _, _, err := svc.CreditTopUp(ctx, initial, LedgerTypeTopUp, "seed", "", ""); err != nil {
		t.Fatal(err)
	}
	price := ModelPrice{Model: "fixture-model", Provider: "platform", PriceVersion: "v1",
		InputMicrosPer1M: MicrosPerUSD, OutputMicrosPer1M: 2 * MicrosPerUSD, MinReserveMicros: DefaultMinReserveMicros}
	if err := svc.PublishModelPrice(ctx, price); err != nil {
		t.Fatal(err)
	}
	var dispatched atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatched.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			http.Error(w, "could not read request", http.StatusInternalServerError)
			return
		}
		if strings.Contains(string(body), `"stream_options"`) {
			http.Error(w, `{"error":{"message":"unsupported stream_options"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"reply"},"finish_reason":"length"}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`)
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer provider.Close()
	model := llm.AIConfig{BaseURL: provider.URL, Model: price.Model, APIKey: "fixture-platform"}
	req := CompletionRequest{Prompt: "question", PriceVersion: price.PriceVersion}
	prepare := func(context.Context) ([]llm.Message, error) {
		return []llm.Message{{Role: "user", Content: llm.Str(req.Prompt)}}, nil
	}
	db := pdb.Raw()
	if _, err := db.ExecContext(ctx, `CREATE TABLE assistant_checkpoint_fixture(tenant_id TEXT NOT NULL,call_id TEXT PRIMARY KEY,content TEXT NOT NULL);
		CREATE TRIGGER hold_checkpoint_settlement BEFORE INSERT ON ai_usage_records BEGIN SELECT RAISE(FAIL,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	var callID string
	save := func(saveCtx context.Context, tx *database.TenantTx, id string, result Completion) error {
		callID = id
		if result.Content != "reply" || result.FinishReason != "length" || result.Usage.PromptTokens != 11 ||
			result.Usage.CompletionTokens != 3 || result.Settlement != nil {
			return fmt.Errorf("unexpected checkpoint result: %+v", result)
		}
		_, err := tx.ExecContext(saveCtx, `INSERT INTO assistant_checkpoint_fixture(tenant_id,call_id,content) VALUES(?,?,?)`, tc.TenantID, id, result.Content)
		return err
	}
	const key = "tg-assistant-201-25"
	if _, err := svc.CompleteChannel(ctx, nil, model, req, key, chat, ChannelQuestion, prepare, save); !errors.Is(err, ErrInferenceAccounting) {
		t.Fatalf("expected settlement to fail after staging the checkpoint: %v", err)
	}
	var state, content, billingKey string
	if err := db.QueryRowContext(ctx, `SELECT c.state,r.content,e.idempotency_key FROM billing_inference_calls c
		JOIN assistant_checkpoint_fixture r ON r.tenant_id=c.tenant_id AND r.call_id=c.id
		JOIN billing_exposures e ON e.tenant_id=c.tenant_id AND e.id=c.id
		WHERE c.tenant_id=? AND c.id=?`, tc.TenantID, callID).Scan(&state, &content, &billingKey); err != nil || state != "ready" || content != "reply" || billingKey != "completion:"+key {
		t.Fatalf("staged result or historical key lost: %s %s %s, %v", state, content, billingKey, err)
	}
	if _, err := svc.CompleteChannel(ctx, nil, model, req, key, chat, ChannelQuestion, prepare); !errors.Is(err, ErrCallAlreadyClaimed) {
		t.Fatalf("pre-checkpoint caller could reuse the request: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER hold_checkpoint_settlement`); err != nil {
		t.Fatal(err)
	}
	restarted := NewService(pdb, database.DialectSQLite)
	for range 2 {
		if err := restarted.RecoverInference(ctx); err != nil {
			t.Fatal(err)
		}
	}
	account, err := restarted.GetAccount(ctx)
	if err != nil || account.AvailableBalanceMicros != initial-17 || account.ReservedExposureMicros != 0 || dispatched.Load() != 2 {
		t.Fatalf("compatibility retry or recovery changed the ledger: %+v, dispatches=%d, %v", account, dispatched.Load(), err)
	}

	writeFailure := errors.New("checkpoint storage unavailable")
	if _, err := svc.CompleteChannel(ctx, nil, model, req, "failed-checkpoint", chat, ChannelQuestion, prepare,
		func(ctx context.Context, tx *database.TenantTx, id string, result Completion) error {
			if err := save(ctx, tx, id, result); err != nil {
				return err
			}
			return writeFailure
		}); !errors.Is(err, ErrInferenceAccounting) || !errors.Is(err, writeFailure) {
		t.Fatalf("checkpoint callback failure lost its typed error: %v", err)
	}
	var saved bool
	if err := db.QueryRowContext(ctx, `SELECT state,EXISTS(SELECT 1 FROM assistant_checkpoint_fixture r
		WHERE r.tenant_id=c.tenant_id AND r.call_id=c.id) FROM billing_inference_calls c
		WHERE c.tenant_id=? AND c.id=?`, tc.TenantID, callID).Scan(&state, &saved); err != nil || state != "sending" || saved {
		t.Fatalf("failed checkpoint staged the journal or leaked a result: %s %v, %v", state, saved, err)
	}

	job := database.NewUUIDv7Hex()
	if _, err := svc.CompleteWiki(ctx, nil, model, req, job, chat.ID, "generate", prepare,
		func(context.Context, *database.TenantTx, string, string) error {
			return errors.New("Wiki wrote a checkpoint after a rejected model request")
		}); !errors.Is(err, ErrInferenceProvider) {
		t.Fatalf("Wiki attempted a compatibility retry: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT e.idempotency_key,c.state FROM billing_exposures e
		JOIN billing_inference_calls c ON c.id=e.id AND c.tenant_id=e.tenant_id
		WHERE e.tenant_id=? AND c.feature_code='wiki_generate'`, tc.TenantID).Scan(&billingKey, &state); err != nil ||
		billingKey != WikiCallKey(job, "generate") || state != "voided" || dispatched.Load() != 5 {
		t.Fatalf("Wiki key or single-attempt policy changed: %s %s, dispatches=%d, %v", billingKey, state, dispatched.Load(), err)
	}
}

func TestInferenceJournalRecoversAcrossCrashBoundaries(t *testing.T) {
	pdb, svc := openBillingTestDB(t)
	const tid = "000000000000700080000000000000aa"
	ctx := tenant.WithContext(context.Background(), tenant.Context{TenantID: tid, ActorID: "u"})
	now := time.Now().UTC()
	svc.nowFn = func() time.Time { return now }
	db := pdb.Raw()
	enabled := true
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.CreditTopUp(ctx, 1_000_000, LedgerTypeTopUp, "seed", "", ""); err != nil {
		t.Fatal(err)
	}
	price := ModelPrice{Model: "m", Provider: "platform", PriceVersion: "v1", InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 2_000_000, MinReserveMicros: 5_000}
	begin := func(key string, sending bool) (string, SettleRequest) {
		t.Helper()
		r := SettleRequest{IdempotencyKey: "completion:" + key, ActorUserID: "u", FeatureCode: "ai_completion", BillingMode: "platform", Provider: "platform", Model: "m", Price: price}
		if key == "ready" {
			r.FeatureCode = ChannelSummary
			r.ManagedChatID = "asset"
			r.CommunityID = "community"
		}
		c, err := svc.admit(ctx, AdmitRequest{IdempotencyKey: r.IdempotencyKey, BillingMode: r.BillingMode, Model: r.Model}, &r)
		if err != nil {
			t.Fatal(err)
		}
		if sending {
			if _, err = db.ExecContext(ctx, `UPDATE billing_inference_calls SET state='sending' WHERE tenant_id=? AND id=?`, tid, c.ExposureID); err != nil {
				t.Fatal(err)
			}
		}
		return c.ExposureID, r
	}
	admitted, _ := begin("admitted", false)
	unknown, _ := begin("unknown", true)
	pending, r := begin("ready", true)
	committed, r2 := begin("committed", true)
	u := llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10, Source: llm.UsageSourceProvider}
	for _, id := range []string{pending, committed} {
		if err := svc.stageOutcome(ctx, tid, id, "ready", &u); err != nil {
			t.Fatal(err)
		}
	}
	r.Usage = u
	r2.Usage = u
	if _, err := svc.SettleUsage(ctx, r2); err != nil {
		t.Fatal(err)
	} // ledger committed, process died before journal acknowledgment.
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER simulate_store_unavailable BEFORE INSERT ON ai_usage_records
		WHEN NEW.idempotency_key='completion:ready' BEGIN SELECT RAISE(FAIL,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(DefaultExposureTTL + time.Minute)
	if err := svc.SetCreditTier(ctx, "prepaid", 0, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AdmitAndReserve(ctx, AdmitRequest{IdempotencyKey: "other", Model: "m"}); !errors.Is(err, ErrInflightLimitExceeded) {
		t.Fatalf("unresolved provider requests must keep their reservation and slot: %v", err)
	}
	restarted := NewService(pdb, database.DialectSQLite)
	restarted.nowFn = func() time.Time { return now }
	if err := restarted.RecoverInference(ctx); err == nil {
		t.Fatal("expected simulated settlement failure")
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER simulate_store_unavailable`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	for range 2 {
		if err := restarted.RecoverInference(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for id, state := range map[string]string{admitted: "voided", pending: "settled", committed: "settled", unknown: "review"} {
		c, err := restarted.readCall(ctx, id)
		if err != nil || c.state != state {
			t.Fatalf("want %s: %+v %v", state, c, err)
		}
	}
	reviews, err := restarted.Reviews(ctx, "")
	if err != nil || len(reviews) != 1 || reviews[0].ID != unknown {
		t.Fatalf("review queue %+v %v", reviews, err)
	}
	decision := ReviewDecision{Action: "settle", EvidenceRef: "invoice/2026/42", Usage: &ConfirmedUsage{Input: 20, Output: 5}}
	for range 2 {
		if err := restarted.ResolveInference(ctx, unknown, "finance-owner", decision); err != nil {
			t.Fatal(err)
		}
	}
	if err := restarted.ResolveInference(ctx, unknown, "finance-owner", ReviewDecision{Action: "waive", EvidenceRef: "changed"}); !errors.Is(err, ErrCallState) {
		t.Fatal(err)
	}
	c, err := restarted.readCall(ctx, unknown)
	if err != nil || c.evidence != decision.EvidenceRef || c.resolvedBy != "finance-owner" || c.state != "settled" {
		t.Fatal(c, err)
	}
	acc, err := restarted.GetAccount(ctx)
	if err != nil || acc.AvailableBalanceMicros != 1_000_000-13-13-30 || acc.ReservedExposureMicros != 0 {
		t.Fatalf("wrong totals %+v %v", acc, err)
	}
	records, err := restarted.ListUsageRecords(ctx, 10)
	if err != nil || len(records) != 3 {
		t.Fatal(records, err)
	}
	for _, record := range records {
		if record.IdempotencyKey == "completion:ready" && (record.FeatureCode != ChannelSummary || record.ManagedChatID != "asset" || record.CommunityID != "community") {
			t.Fatalf("recovery lost channel attribution: %+v", record)
		}
	}
	foreign := tenant.WithContext(ctx, tenant.Context{TenantID: "other"})
	if _, err := restarted.readCall(foreign, unknown); !errors.Is(err, ErrCallNotFound) {
		t.Fatal(err)
	}
	if _, err := svc.admit(ctx, AdmitRequest{IdempotencyKey: r.IdempotencyKey, Model: "m"}, &r); !errors.Is(err, ErrCallAlreadyClaimed) {
		t.Fatal(err)
	}

	waived, _ := begin("waived", true)
	if err := svc.stageOutcome(ctx, tid, waived, "review", nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := svc.ResolveInference(ctx, waived, "finance-owner", ReviewDecision{Action: "waive", EvidenceRef: "provider-case-42"}); err != nil {
			t.Fatal(err)
		}
	}
	if c, err := svc.readCall(ctx, waived); err != nil || c.state != "voided" {
		t.Fatal(c, err)
	}
}

func TestConfirmedRoleOnlyInferenceRecoverySettlesOnceAndBYOKIsFree(t *testing.T) {
	pdb, svc := openBillingTestDB(t)
	ctx := tenant.WithContext(t.Context(), tenant.DefaultSelfHostedContext("fixture-owner", "en-US"))
	enabled := true
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	const initial int64 = 100_000
	if _, _, err := svc.CreditTopUp(ctx, initial, LedgerTypeTopUp, "seed", "", ""); err != nil {
		t.Fatal(err)
	}
	price := ModelPrice{Model: "fixture-model", Provider: "platform", PriceVersion: "v1",
		InputMicrosPer1M: MicrosPerUSD, OutputMicrosPer1M: 2 * MicrosPerUSD, MinReserveMicros: DefaultMinReserveMicros}
	if err := svc.PublishModelPrice(ctx, price); err != nil {
		t.Fatal(err)
	}
	var dispatched atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dispatched.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"id":"chatcmpl-accepted","choices":[{"index":0,"delta":{"role":"assistant"}}]}`)
	}))
	defer provider.Close()
	model := llm.AIConfig{BaseURL: provider.URL, Model: price.Model, APIKey: "fixture-platform"}
	platform := CompletionRequest{Prompt: "measure accepted input without output", PriceVersion: price.PriceVersion}
	db := pdb.Raw()
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER hold_role_only_settlement BEFORE INSERT ON ai_usage_records
		WHEN NEW.idempotency_key='completion:platform-role' BEGIN SELECT RAISE(FAIL,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Complete(ctx, nil, model, platform, "platform-role"); !errors.Is(err, ErrInferenceAccounting) {
		t.Fatalf("confirmed interruption did not stage estimated usage before settlement failure: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER hold_role_only_settlement`); err != nil {
		t.Fatal(err)
	}
	restarted := NewService(pdb, database.DialectSQLite)
	for range 2 {
		if err := restarted.RecoverInference(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := restarted.Complete(ctx, nil, model, platform, "platform-role"); !errors.Is(err, ErrCallAlreadyClaimed) {
		t.Fatalf("recovery authorized a repeated upstream dispatch: %v", err)
	}
	keys, err := crypto.NewKeyRing("v1", map[string][32]byte{"v1": {1}})
	if err != nil {
		t.Fatal(err)
	}
	vault := NewBYOKStore(pdb.Scoped(), keys, netpolicy.DeployModeSelfHosted)
	credential, err := vault.SaveCredential(ctx, "fixture", "openai", provider.URL, "fixture-byok", 4096)
	if err != nil {
		t.Fatal(err)
	}
	byok := CompletionRequest{Prompt: platform.Prompt, CredentialID: credential.ID, Model: price.Model}
	if _, err := restarted.Complete(ctx, vault, llm.AIConfig{}, byok, "byok-role"); !errors.Is(err, ErrInferenceProvider) {
		t.Fatalf("confirmed BYOK interruption did not settle: %v", err)
	}
	records, err := restarted.ListUsageRecords(ctx, 10)
	if err != nil || len(records) != 2 || dispatched.Load() != 2 {
		t.Fatalf("expected exactly two settled responses and provider dispatches: %+v %v calls=%d", records, err, dispatched.Load())
	}
	var charged int64
	for _, record := range records {
		if record.UsageSource != llm.UsageSourceEstimated || record.InputTokens <= 0 || record.OutputTokens != 0 {
			t.Fatalf("incorrect confirmed input-only usage: %+v", record)
		}
		switch record.BillingMode {
		case BillingModePlatform:
			charged = record.TotalCostMicros
			if charged != int64(record.InputTokens) {
				t.Fatalf("incorrect input-only wallet debit: %+v", record)
			}
		case BillingModeBYOK:
			if record.TotalCostMicros != 0 {
				t.Fatalf("platform charged BYOK usage: %+v", record)
			}
		default:
			t.Fatalf("unexpected billing mode: %+v", record)
		}
	}
	account, err := restarted.GetAccount(ctx)
	var debits int
	countErr := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_ledger WHERE tenant_id=? AND entry_type=?`,
		tenant.DefaultTenantID, LedgerTypeAIUsage).Scan(&debits)
	if err != nil || countErr != nil || charged <= 0 || debits != 1 || account.ReservedExposureMicros != 0 || account.AvailableBalanceMicros != initial-charged {
		t.Fatalf("incorrect post-recovery account: %+v debits=%d errors=%v %v", account, debits, err, countErr)
	}
}
