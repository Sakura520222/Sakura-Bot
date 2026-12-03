// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-sql-driver/mysql"
)

func TestMySQLAssistantBilledWebhook(t *testing.T) {
	testMySQLAssistantBilling(t, false, false, false)
}
func TestMySQLAssistantBilledPolling(t *testing.T) {
	testMySQLAssistantBilling(t, true, false, false)
}
func TestMySQLAssistantBilledSharedQAWebhook(t *testing.T) {
	testMySQLAssistantBilling(t, false, true, false)
}
func TestMySQLAssistantReplySettlementRecovery(t *testing.T) {
	testMySQLAssistantBilling(t, false, false, true)
}

func testMySQLAssistantBilling(t *testing.T, polling, shared, recovery bool) {
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN not configured")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "sakura_asst_" + database.NewUUIDv7Hex()
	if _, err = admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	}()
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = name
	if _, err = runner.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var billed, receipts atomic.Int32
	answer := "Answer [1]"
	if recovery {
		answer += "\n" + strings.Repeat("进度明细：按计划发布。\n", 420) + "完整回答结束。"
	}
	answerJSON, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	sentParts := make(chan string, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/chat/completions":
			if !strings.Contains(string(body), "isolated launch") || (strings.Contains(string(body), "OTHER_TENANT") || strings.Contains(string(body), "PROTECTED_FIXTURE") || strings.Contains(string(body), "LEGACY_PRIVATE_FIXTURE")) || r.Header.Get("Authorization") != "Bearer MODEL_FIXTURE" {
				t.Error("model scope or key")
			}
			billed.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"content":%s},"finish_reason":"length"}],"usage":{"prompt_tokens":11,"completion_tokens":4}}`+"\n", answerJSON)
			fmt.Fprintln(w, "data: [DONE]")
		case "/bot101:main/getChat":
			fmt.Fprint(w, `{"ok":true,"result":{"id":-100555222,"type":"channel"}}`)
		case "/bot101:main/getChatMember":
			fmt.Fprint(w, `{"ok":true,"result":{"status":"administrator","user":{"id":101,"is_bot":true}}}`)
		case "/bot102:assistant/getChatMember":
			if strings.Contains(string(body), `"user_id":102`) {
				fmt.Fprint(w, `{"ok":true,"result":{"status":"administrator","user":{"id":102,"is_bot":true}}}`)
			} else {
				fmt.Fprint(w, `{"ok":true,"result":{"status":"member","user":{"id":33,"is_bot":false}}}`)
			}
		case "/bot102:assistant/sendMessage":
			if recovery {
				var part struct {
					Text    string `json:"text"`
					ChatID  int64  `json:"chat_id"`
					Topic   int    `json:"message_thread_id"`
					Protect bool   `json:"protect_content"`
				}
				if json.Unmarshal(body, &part) != nil || part.ChatID != -100555111 || part.Topic != 44 || !part.Protect || part.Text == "" {
					t.Error("recovered delivery lost its chat, topic, protection or text")
				}
				select {
				case sentParts <- part.Text:
				default:
					t.Error("unexpected additional assistant delivery")
				}
			} else {
				warning := i18n.TLang("en-US", "ai.completion.finish.length", nil)
				if !strings.Contains(string(body), "Answer [1]") || !strings.Contains(string(body), "https://t.me/c/555222/1") || !strings.Contains(string(body), `"message_thread_id":44`) || !strings.Contains(string(body), warning) {
					t.Errorf("reply missing evidence, topic or model finish notice: %s", body)
				}
			}
			receipts.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":12}}`)
		default:
			t.Error("unexpected synthetic upstream", r.URL.Path)
		}
	}))
	defer up.Close()
	transport := "HOSTED_ASSISTANT_BOT_TOKEN=102:assistant\nASSISTANT_WEBHOOK_SECRET=assistant-test\nASSISTANT_WEBHOOK_PUBLIC_URL=\n"
	if polling {
		transport = "SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nSAKURA_MULTI_REPLICA=false\nQA_BOT_TOKEN=102:assistant\n"
	}
	if shared {
		transport = "SAKURA_DEPLOY_MODE=saas\nQA_BOT_TRANSPORT=webhook\nQA_BOT_EXEC_MODE=external\nQA_BOT_TOKEN=102:assistant\nHOSTED_ASSISTANT_BOT_TOKEN=102:assistant\nINTERNAL_SERVICE_SECRET=internal-fixture\nASSISTANT_WEBHOOK_SECRET=assistant-test\nASSISTANT_WEBHOOK_PUBLIC_URL=https://qa.example.com/webhooks/telegram/bot/assistant\nSAKURA_MASTER_KEK=" + strings.Repeat("12", 32) + "\n"
	}
	settings := newTestConfigWithEnv(t, "TELEGRAM_BOT_TOKEN=101:main\nTELEGRAM_WEBHOOK_SECRET=main-test\n"+transport)
	setTestPurposePool(t, settings, up.URL, "MODEL_FIXTURE", map[string]string{"assistant": "test-chat", "summary": "other-summary"})
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	archive := knowledgearchive.NewStore(pdb.Scoped(), database.DialectMySQL)
	svc := billing.NewService(pdb, database.DialectMySQL)
	api := tg.NewDirectBotAPI(tg.WithDirectBaseURL(up.URL))
	newRuntime := botingress.NewAssistant
	if polling {
		newRuntime = botingress.NewPollingAssistant
	} else if shared {
		newRuntime = botingress.NewQAWebhookAssistant
	}
	as, err := newRuntime(settings, pdb, database.DialectMySQL, api, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := New(Deps{Config: settings, HostedAssistant: as, TenantRepo: repo, DirectBotAPI: api, KnowledgeArchive: archive, Billing: svc})
	as.UseAssistantEngine(server)
	if polling {
		e, closeEngine, err := OpenPollingAssistantEngine(settings, pdb, api, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer closeEngine()
		as.UseAssistantEngine(e)
		if as.Handler != nil {
			t.Fatal("polling QA unexpectedly installed a webhook")
		}
	}
	t.Cleanup(server.ClosePrivateKnowledge)
	ten, comm, err := repo.CreateTenant(t.Context(), "paid", "Paid", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	ownerID := database.NewUUIDv7Hex()
	if _, err = db.Exec(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone,is_platform_owner) VALUES(?,?,'test','active','en-US','UTC',FALSE)`, ownerID, "fixture-"+ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')`, ten.ID, ownerID); err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: ten.ID, ActorID: ownerID, CommunityID: comm.ID, Roles: []string{tenant.RoleTenantOwner}})
	group, err := repo.BindManagedChat(ctx, comm.ID, -100555111, tenant.ChatTypeSupergroup, "G", "")
	if err != nil {
		t.Fatal(err)
	}
	source, err := repo.BindManagedChat(ctx, comm.ID, -100555222, tenant.ChatTypeChannel, "S", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = archive.SetEnabled(ctx, *source, true); err != nil {
		t.Fatal(err)
	}
	if err = archive.Apply(ctx, *source, 1, []knowledgearchive.Mutation{{ProtectionKnown: true, MessageID: 1, PublishedAt: time.Now().Unix() + 1, Text: "isolated launch"}}); err != nil {
		t.Fatal(err)
	}
	if err = archive.Apply(ctx, *source, 2, []knowledgearchive.Mutation{{MessageID: 2, ProtectionKnown: true, Protected: true, PublishedAt: time.Now().Unix() + 1, Text: "PROTECTED_FIXTURE"}, {MessageID: 3, PublishedAt: time.Now().Unix() + 1, Text: "LEGACY_PRIVATE_FIXTURE"}}); err != nil {
		t.Fatal(err)
	}
	p, err := archive.SetChannelAI(ctx, *source, knowledgearchive.ChannelAISettings{Assistant: true, Model: "test-chat"})
	if err != nil {
		t.Fatal(err)
	}
	price := billing.ModelPrice{Provider: "platform", Model: "test-chat", PriceVersion: "one", InputMicrosPer1M: 1000000, OutputMicrosPer1M: 2000000, MinReserveMicros: 10, ContextWindow: 32000}
	if err = svc.PublishModelPrice(ctx, price); err != nil {
		t.Fatal(err)
	}
	if _, _, err = svc.CreditTopUp(ctx, 100000, billing.LedgerTypeTopUp, "seed-billing", "", ""); err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err = svc.UpdateAccountSettings(ctx, billing.AccountSettingsPatch{AIEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	configure := func(role string, consent bool, want int) {
		body := fmt.Sprintf(`{"source_asset":%q,"channel_version":%q,"price_version":"one","audience":"members","ask":true,"share_with_group":%t}`, source.ID, p.Version, consent)
		req := httptest.NewRequest("PUT", "/", strings.NewReader(body))
		req.SetPathValue("community_id", comm.ID)
		req.SetPathValue("asset_id", group.ID)
		req.SetPathValue("alias", "launch")
		actor := tenant.Context{TenantID: ten.ID, CommunityID: comm.ID, ActorID: ownerID, Roles: []string{role}}
		req = req.WithContext(ContextWithUser(tenant.WithContext(req.Context(), actor), WebUIUser{UserID: ownerID}))
		w := httptest.NewRecorder()
		server.assistantGrants(w, req)
		if w.Code != want {
			t.Fatalf("group grant: %d %s", w.Code, w.Body.String())
		}
	}
	configure(tenant.RoleCommunityAdmin, true, 403)
	configure(tenant.RoleTenantOwner, false, 400)
	configure(tenant.RoleTenantOwner, true, 200)
	submit := func(id int64) {
		t.Helper()
		// The first "launch" selects the grant alias. The question itself must
		// match a live excerpt when this fixture uses local keyword retrieval.
		raw := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":%d,"message_thread_id":44,"from":{"id":33},"chat":{"id":-100555111,"type":"supergroup"},"text":"/ask launch when is the launch?"}}`, id, id-1, time.Now().Unix())
		if polling {
			handled, err := as.RoutePollingAssistant(t.Context(), []byte(raw))
			if err != nil || !handled {
				t.Fatal("polling intake", handled, err)
			}
			return
		}
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/assistant", strings.NewReader(raw))
		req.Header.Set(botapi.HeaderSecretToken, "assistant-test")
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("webhook %d", w.Code)
		}
	}
	for range 2 {
		submit(10)
	}
	if recovery {
		reopened, err := sql.Open("mysql", cfg.FormatDSN())
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		replacementDB := database.NewPlatformDB(reopened)
		replacementArchive := knowledgearchive.NewStore(replacementDB.Scoped(), database.DialectMySQL)
		replacementBilling := billing.NewService(replacementDB, database.DialectMySQL)
		replacement, err := newRuntime(settings, replacementDB, database.DialectMySQL, api, nil)
		if err != nil {
			t.Fatal(err)
		}
		replacementServer := New(Deps{Config: settings, HostedAssistant: replacement, TenantRepo: tenantstore.NewRepository(replacementDB),
			DirectBotAPI: api, KnowledgeArchive: replacementArchive, Billing: replacementBilling})
		defer replacementServer.ClosePrivateKnowledge()
		replacement.UseAssistantEngine(replacementServer)
		wantReply := answer + "\n\n" + i18n.TLang("en-US", "ai.completion.finish.length", nil) + "\n\n" +
			i18n.TLang("en-US", "assistant.sources", nil) + "\n[1] https://t.me/c/555222/1"
		testAssistantSettlementRecovery(t, ctx, reopened, as, replacement, replacementBilling, *source, replacementArchive, submit,
			wantReply, &billed, &receipts, sentParts)
		return
	}
	worker := as
	if shared {
		_, err := db.Exec(`INSERT INTO telegram_webhook_inbox(account_id,bot_id,update_id,tenant_id,partition_key,kind,payload,status,available_at,created_at)
			VALUES('assistant',102,9,?,'qa:29','qa_legacy','{}','pending',0,?)`, tenant.DefaultTenantID, time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		var e error
		worker, e = newRuntime(settings, pdb, database.DialectMySQL, api, nil)
		if e != nil {
			t.Fatal(e)
		}
		engine, closeEngine, e := OpenPollingAssistantEngine(settings, pdb, api, nil)
		if e != nil {
			t.Fatal(e)
		}
		defer closeEngine()
		worker.UseAssistantEngine(engine)
	}
	if worked, err := worker.ProcessOne(t.Context()); !worked || err != nil {
		t.Fatal("worker", worked, err)
	}
	if shared {
		var status string
		if err := db.QueryRow(`SELECT status FROM telegram_webhook_inbox
			WHERE account_id='assistant' AND bot_id=102 AND update_id=9 AND tenant_id=?`, tenant.DefaultTenantID).
			Scan(&status); err != nil || status != "pending" {
			t.Fatal("hosted worker claimed an original QA update", status, err)
		}
	}
	var rows int
	err = db.QueryRow(`SELECT COUNT(*) FROM ai_usage_records WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND feature_code='channel_question' AND input_tokens=11 AND output_tokens=4 AND total_cost_micros=19`, ten.ID, comm.ID, source.ID).Scan(&rows)
	if err != nil || rows != 1 || billed.Load() != 1 || receipts.Load() != 1 {
		t.Fatalf("journal %d model %d delivery %d: %v", rows, billed.Load(), receipts.Load(), err)
	}
}

func testAssistantSettlementRecovery(
	t *testing.T, ctx context.Context, db *sql.DB, first, replacement *botingress.Runtime,
	bill *billing.Service, source tenant.ManagedChat, archive *knowledgearchive.Store, submit func(int64),
	wantReply string, modelCalls, sends *atomic.Int32, sentParts <-chan string,
) {
	t.Helper()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	blockSettlement := func() {
		t.Helper()
		exec(`CREATE TRIGGER fixture_pause_assistant_billing BEFORE INSERT ON ai_usage_records FOR EACH ROW
			SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic assistant settlement failure'`)
	}
	defer func() {
		if _, err := db.ExecContext(ctx, `DROP TRIGGER IF EXISTS fixture_pause_assistant_billing`); err != nil {
			t.Error(err)
		}
	}()
	due := func(id int64) {
		t.Helper()
		exec(`UPDATE telegram_webhook_inbox SET available_at=0
			WHERE tenant_id=? AND account_id='assistant' AND bot_id=102 AND update_id=? AND status='pending'`, source.TenantID, id)
	}
	process := func(worker *botingress.Runtime, phase string) {
		t.Helper()
		if worked, err := worker.ProcessOne(ctx); err != nil || !worked {
			t.Fatalf("%s: worked=%t err=%v", phase, worked, err)
		}
	}
	ready := func(id int64) (string, int) {
		t.Helper()
		var call, state, usageJSON, inbox string
		var nextPart int
		if err := db.QueryRowContext(ctx, `SELECT c.id,c.state,c.usage_json,r.next_part,i.status
			FROM assistant_replies r JOIN billing_inference_calls c ON c.tenant_id=r.tenant_id AND c.id=r.billing_call_id
			JOIN telegram_webhook_inbox i ON i.tenant_id=r.tenant_id AND i.bot_id=r.bot_id AND i.update_id=r.update_id AND i.account_id='assistant'
			WHERE r.tenant_id=? AND r.bot_id=102 AND r.update_id=?`, source.TenantID, id).
			Scan(&call, &state, &usageJSON, &nextPart, &inbox); err != nil {
			t.Fatalf("usage and reply were not committed together: %v", err)
		}
		var usage llm.Usage
		if err := json.Unmarshal([]byte(usageJSON), &usage); err != nil || usage.PromptTokens != 11 || usage.CompletionTokens != 4 || usage.Source != llm.UsageSourceProvider {
			t.Fatalf("ready usage=%+v err=%v", usage, err)
		}
		if call == "" || state != "ready" || nextPart != 0 || inbox != "pending" {
			t.Fatalf("unsettled reply advanced: call=%q state=%s cursor=%d inbox=%s", call, state, nextPart, inbox)
		}
		rows, err := db.QueryContext(ctx, `SELECT part_number,part_text FROM assistant_reply_parts
			WHERE tenant_id=? AND bot_id=102 AND update_id=? ORDER BY part_number`, source.TenantID, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var complete strings.Builder
		var parts int
		for rows.Next() {
			var number int
			var part string
			if err := rows.Scan(&number, &part); err != nil || number != parts {
				t.Fatalf("ready reply part %d, want %d: %v", number, parts, err)
			}
			complete.WriteString(part)
			parts++
		}
		if err := rows.Err(); err != nil || parts < 2 || complete.String() != wantReply {
			t.Fatalf("ready response is incomplete: %d parts, err=%v", parts, err)
		}
		return call, parts
	}
	assertCharges := func(id int64, want int) {
		t.Helper()
		key := fmt.Sprintf("completion:tg-assistant-102-%d", id)
		var records, cost, ledger, debit int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(total_cost_micros),0) FROM ai_usage_records
			WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND feature_code='channel_question' AND idempotency_key=?`,
			source.TenantID, source.CommunityID, source.ID, key).Scan(&records, &cost); err != nil || records != want || cost != 19*want {
			t.Fatalf("usage count=%d cost=%d, want count=%d cost=%d: %v", records, cost, want, 19*want, err)
		}
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(amount_micros),0) FROM usage_ledger
			WHERE tenant_id=? AND entry_type=? AND idempotency_key=?`, source.TenantID, billing.LedgerTypeAIUsage, "usage:"+key).
			Scan(&ledger, &debit); err != nil || ledger != want || debit != -19*want {
			t.Fatalf("ledger count=%d debit=%d, want count=%d debit=%d: %v", ledger, debit, want, -19*want, err)
		}
	}
	recoverBilling := func(call string) {
		t.Helper()
		exec(`DROP TRIGGER fixture_pause_assistant_billing`)
		exec(`UPDATE billing_inference_calls SET retry_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE tenant_id=? AND id=? AND state='ready'`, source.TenantID, call)
		for range 2 {
			if err := bill.RecoverInference(ctx); err != nil {
				t.Fatal(err)
			}
		}
		var state string
		if err := db.QueryRowContext(ctx, `SELECT state FROM billing_inference_calls WHERE tenant_id=? AND id=?`, source.TenantID, call).
			Scan(&state); err != nil || state != "settled" {
			t.Fatalf("recovery did not settle the original call: %s %v", state, err)
		}
	}
	assertFinished := func(id int64, want string) {
		t.Helper()
		var state string
		var hasReply, hasParts bool
		if err := db.QueryRowContext(ctx, `SELECT i.status,EXISTS(SELECT 1 FROM assistant_replies r
			WHERE r.tenant_id=i.tenant_id AND r.bot_id=i.bot_id AND r.update_id=i.update_id),
			EXISTS(SELECT 1 FROM assistant_reply_parts p WHERE p.tenant_id=i.tenant_id AND p.bot_id=i.bot_id AND p.update_id=i.update_id)
			FROM telegram_webhook_inbox i
			WHERE i.tenant_id=? AND i.account_id='assistant' AND i.bot_id=102 AND i.update_id=?`, source.TenantID, id).
			Scan(&state, &hasReply, &hasParts); err != nil || state != want || hasReply || hasParts {
			t.Fatalf("terminal receipt status=%s saved reply=%t parts=%t, want %s without saved content: %v", state, hasReply, hasParts, want, err)
		}
	}

	blockSettlement()
	process(first, "first worker with settlement blocked")
	call, parts := ready(10)
	assertCharges(10, 0)
	if modelCalls.Load() != 1 || sends.Load() != 0 {
		t.Fatalf("before settlement: model=%d sends=%d", modelCalls.Load(), sends.Load())
	}
	due(10)
	process(replacement, "replacement worker before settlement")
	if again, _ := ready(10); again != call || modelCalls.Load() != 1 || sends.Load() != 0 {
		t.Fatal("replacement consumed or redispatched an unsettled reply")
	}
	exec(`UPDATE billing_inference_calls SET retry_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE tenant_id=? AND id=?`, source.TenantID, call)
	if err := bill.RecoverInference(ctx); err == nil || !strings.Contains(err.Error(), "synthetic assistant settlement failure") {
		t.Fatalf("fixture did not stop settlement at the usage insert: %v", err)
	}
	ready(10)
	recoverBilling(call)
	assertCharges(10, 1)
	due(10)
	for range parts {
		process(replacement, "replacement delivers settled reply")
	}
	var delivered strings.Builder
	for range parts {
		select {
		case text := <-sentParts:
			delivered.WriteString(text)
		default:
			t.Fatal("the recovered answer did not send every part")
		}
	}
	if delivered.String() != wantReply || sends.Load() != int32(parts) || modelCalls.Load() != 1 {
		t.Fatalf("recovered delivery bytes=%d want=%d, sends=%d model=%d", delivered.Len(), len(wantReply), sends.Load(), modelCalls.Load())
	}
	assertFinished(10, "done")
	assertCharges(10, 1)

	submit(11)
	blockSettlement()
	process(replacement, "second request stages reply")
	revokedCall, _ := ready(11)
	assertCharges(11, 0)
	if err := archive.BlockTelegramEvidence(ctx, source, 1); err != nil {
		t.Fatal(err)
	}
	recoverBilling(revokedCall)
	assertCharges(11, 1)
	due(11)
	process(replacement, "settled reply after Telegram evidence revocation")
	assertFinished(11, "rejected")
	if len(sentParts) != 0 || sends.Load() != int32(parts) || modelCalls.Load() != 2 {
		t.Fatalf("revoked source was sent or the model repeated: sends=%d model=%d", sends.Load(), modelCalls.Load())
	}
	account, err := bill.GetAccount(ctx)
	if err != nil || account.AvailableBalanceMicros != 100_000-2*19 || account.ReservedExposureMicros != 0 {
		t.Fatalf("unexpected balance after recovery and revocation: %+v %v", account, err)
	}
}
