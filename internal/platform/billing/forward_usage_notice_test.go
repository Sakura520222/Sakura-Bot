package billing

import (
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestForwardingUsageNoticeTracksSettledUTCUsage(t *testing.T) {
	pdb, svc := openBillingTestDB(t)
	db := pdb.Raw()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE forwarding_rules (id TEXT,tenant_id TEXT,community_id TEXT,source_asset TEXT,target_asset TEXT,external_source TEXT,mode TEXT);
CREATE TABLE forward_smart_policies (tenant_id TEXT,rule_id TEXT,policy_json TEXT);
CREATE TABLE managed_chats (id TEXT,tenant_id TEXT,community_id TEXT,telegram_chat_id INTEGER,username TEXT,title TEXT);
CREATE TABLE external_source_chats (id TEXT,tenant_id TEXT,community_id TEXT,telegram_chat_id INTEGER,username TEXT,title TEXT);`)
	tid, foreign := strings.Repeat("a", 32), strings.Repeat("b", 32)
	cid, otherCommunity := strings.Repeat("c", 32), strings.Repeat("d", 32)
	rule := strings.Repeat("e", 32)
	exec(`INSERT INTO forwarding_rules(id,tenant_id,community_id,source_asset,target_asset,mode) VALUES (?,?,?,'src','dst','smart')`, rule, tid, cid)
	exec(`INSERT INTO forward_smart_policies VALUES(?,?,'{"daily_token_alert":10}')`, tid, rule)
	exec(`INSERT INTO managed_chats VALUES('src',?,?,-1001,'source_public','Source'),('dst',?,?,-1002,'target_public','Target')`, tid, cid, tid, cid)

	now := time.Date(2026, 11, 27, 23, 59, 59, 0, time.UTC)
	svc.nowFn = func() time.Time { return now.In(time.FixedZone("fixture-local", 8*60*60)) }
	settle := func(scope, community, suffix, mode string, input, output int) *SettleResult {
		t.Helper()
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: scope, CommunityID: community})
		result, err := svc.SettleUsage(ctx, SettleRequest{
			IdempotencyKey: forwardUsageKey + rule + ":" + suffix, FeatureCode: SmartForward, CommunityID: community,
			BillingMode: mode, Price: ModelPrice{InputMicrosPer1M: 1_000_000},
			Usage: llm.Usage{PromptTokens: input, CompletionTokens: output},
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	list := func(scope string) []Notice {
		t.Helper()
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: scope})
		summary, err := NewPaymentRouter(svc).Summary(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var notices []Notice
		for _, n := range summary.Notices {
			if n.Kind == "forwarding_usage" {
				notices = append(notices, n)
			}
		}
		return notices
	}
	settle(foreign, cid, "foreign", BillingModeBYOK, 99, 1)
	settle(tid, otherCommunity, "other-community", BillingModeBYOK, 99, 1)
	settle(tid, cid, "first", BillingModePlatform, 4, 1)
	if len(list(tid)) != 0 || len(list(foreign)) != 0 {
		t.Fatal("unrelated usage reached the rule's threshold")
	}
	if r := settle(tid, cid, "second", BillingModeBYOK, 3, 2); r.TotalCostMicros != 0 {
		t.Fatal("BYOK generated a platform charge")
	}
	if r := settle(tid, cid, "second", BillingModeBYOK, 3, 2); !r.AlreadySettled {
		t.Fatal("settlement retry was not idempotent")
	}
	settle(tid, cid, "same-day", BillingModePlatform, 99, 1)
	first := list(tid)
	if len(first) != 1 || first[0].Ref != rule || first[0].ForwardUsage == nil {
		t.Fatalf("unexpected notices: %+v", first)
	}
	v := first[0].ForwardUsage
	if v.UTCDate != "2026-11-27" || v.Tokens != 10 || v.Threshold != 10 ||
		v.Source.Username != "source_public" || v.Target.Title != "Target" {
		t.Fatalf("incorrect usage snapshot: %+v", v)
	}
	now = now.Add(time.Second)
	settle(tid, cid, "new-day-below", BillingModeBYOK, 8, 1)
	if len(list(tid)) != 1 {
		t.Fatal("UTC day reused yesterday's usage")
	}
	settle(tid, cid, "new-day-cross", BillingModeBYOK, 0, 1)
	second := list(tid)
	if len(second) != 2 || second[0].ForwardUsage == nil || second[0].ForwardUsage.UTCDate != "2026-11-28" || second[0].ForwardUsage.Tokens != 10 {
		t.Fatalf("UTC rollover did not record a fresh notice: %+v", second)
	}
	exec(`UPDATE forward_smart_policies SET policy_json='{"daily_token_alert":0}' WHERE tenant_id=? AND rule_id=?`, tid, rule)
	now = now.AddDate(0, 0, 1)
	settle(tid, cid, "off", BillingModeBYOK, 99, 1)
	if len(list(tid)) != 2 || len(list(foreign)) != 0 {
		t.Fatal("disabled alert or another tenant produced a notice")
	}
}
