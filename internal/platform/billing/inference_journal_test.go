package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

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
