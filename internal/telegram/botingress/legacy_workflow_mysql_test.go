package botingress

import (
	"database/sql"
	"github.com/Sakura520222/Sakura-Bot/internal/db/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"strings"
	"testing"
)

func TestMySQLWorkflowLegacyGuardSignals(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, d database.Dialect) {
		ctx := t.Context()
		pdb := database.NewPlatformDB(db)
		repo := tenantstore.NewRepository(pdb)
		store := guard.New(db)
		if e := store.Initialize(ctx); e != nil {
			t.Fatal(e)
		}
		if e := tenantstore.ExpandHighRiskLegacyTables(ctx, db); e != nil {
			t.Fatal(e)
		}
		flows := automation.New(pdb, d, nil)
		store.WorkflowSignal = flows.LegacyGuardSignal
		uid := database.NewUUIDv7Hex()
		tc := tenant.DefaultSelfHostedContext(uid, "en-US")
		scoped := tenant.WithContext(ctx, tc)
		exec := func(q string, args ...any) {
			t.Helper()
			if _, e := db.Exec(q, args...); e != nil {
				t.Fatal(e)
			}
		}
		count := func(want int, q string, args ...any) {
			t.Helper()
			var n int
			if e := db.QueryRow(q, args...).Scan(&n); e != nil || n != want {
				t.Fatalf("count %d expected %d: %v", n, want, e)
			}
		}
		exec("INSERT INTO platform_users(id,username,display_name) VALUES(?,'wflegacy','fixture')", uid)
		exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')", tc.TenantID, uid)
		chat, e := repo.BindManagedChat(scoped, tc.CommunityID, -1000000006222, tenant.ChatTypeSupergroup, "Legacy", "")
		if e != nil {
			t.Fatal(e)
		}
		for _, k := range []string{automation.GuardReport, automation.AIClassified} {
			cond := "report"
			if k == automation.AIClassified {
				cond = "guard violation spam"
			}
			if _, e := flows.Save(scoped, tc.CommunityID, "", 0, true, automation.Definition{Name: k, Trigger: k, Asset: chat.ID, Contains: cond, Then: []automation.Step{{Kind: "notice", Text: k}}}); e != nil {
				t.Fatal(e)
			}
		}
		caseID := database.NewUUIDv7Hex()
		e = store.Reader(ctx, func(st *guard.Store) error {
			return st.CreateCase(ctx, guard.CaseInsert{ID: caseID, EventKey: strings.Repeat("c", 64), ChatID: chat.TelegramChatID, UserID: 42, Action: "report", Status: "pending"})
		})
		if e != nil {
			t.Fatal(e)
		}
		token := strings.Repeat("f", 32)
		exec("INSERT INTO moderation_ai_reports(case_id,user_id,status,token,attempts,payload,retry_at,created_at,updated_at) VALUES(?,42,'processing',?,1,'{}',NOW(),NOW(),NOW())", caseID, token)
		verdict := map[string]any{"verdict": map[string]any{"verdict": "violation", "category": "spam", "reason": "MODEL_FIXTURE_USER_TEXT"}}
		for range 2 {
			if e := store.Reader(ctx, func(st *guard.Store) error { _, e := st.FinishAIReport(ctx, caseID, token, verdict); return e }); e != nil {
				t.Fatal(e)
			}
		}
		for range 2 {
			v, e := flows.ProcessOne(ctx)
			if e != nil || !v {
				t.Fatal(v, e)
			}
		}
		count(2, "SELECT COUNT(*) FROM workflow_signals WHERE tenant_id=?", tc.TenantID)
		count(2, "SELECT COUNT(*) FROM workflow_actions WHERE tenant_id=? AND detail IN ('guard.report','ai.classified')", tc.TenantID)
		count(0, "SELECT COUNT(*) FROM workflow_signals WHERE tenant_id=? AND sample LIKE '%MODEL_FIXTURE%'", tc.TenantID)
		// A late completion for the old case cannot retarget a new managed
		// asset, even when it uses the same Telegram peer in the same tenant.
		if e := repo.RemoveManagedChat(scoped, tc.CommunityID, chat.ID); e != nil {
			t.Fatal(e)
		}
		rebound, e := repo.BindManagedChat(scoped, tc.CommunityID, chat.TelegramChatID, tenant.ChatTypeSupergroup, "new binding", "")
		if e != nil {
			t.Fatal(e)
		}
		if rebound.ID == chat.ID {
			t.Fatal("expected new binding")
		}
		e = store.Reader(ctx, func(st *guard.Store) error { _, e := st.FinishAIReport(ctx, caseID, token, verdict); return e })
		if e != nil {
			t.Fatal(e)
		}
		count(0, "SELECT COUNT(*) FROM workflow_signals WHERE tenant_id=? AND asset_id=?", tc.TenantID, rebound.ID)
	})
}
