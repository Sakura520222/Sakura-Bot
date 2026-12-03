// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"database/sql"
	"fmt"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-sql-driver/mysql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMySQLAssistantBilledWebhook(t *testing.T) {
	testMySQLAssistantBilling(t, false)
}
func TestMySQLAssistantBilledPolling(t *testing.T)         { testMySQLAssistantBilling(t, true) }
func TestMySQLAssistantBilledSharedQAWebhook(t *testing.T) { testMySQLAssistantBilling(t, false, true) }
func testMySQLAssistantBilling(t *testing.T, polling bool, sharedMode ...bool) {
	shared := len(sharedMode) > 0 && sharedMode[0]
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
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/chat/completions":
			if !strings.Contains(string(body), "isolated launch") || (strings.Contains(string(body), "OTHER_TENANT") || strings.Contains(string(body), "PROTECTED_FIXTURE") || strings.Contains(string(body), "LEGACY_PRIVATE_FIXTURE")) || r.Header.Get("Authorization") != "Bearer MODEL_FIXTURE" {
				t.Error("model scope or key")
			}
			billed.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"Answer [1]"},"finish_reason":"length"}],"usage":{"prompt_tokens":11,"completion_tokens":4}}`)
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
			warning := i18n.TLang("en-US", "ai.completion.finish.length", nil)
			if !strings.Contains(string(body), "Answer [1]") || !strings.Contains(string(body), "https://t.me/c/555222/1") || !strings.Contains(string(body), `"message_thread_id":44`) || !strings.Contains(string(body), warning) {
				t.Errorf("reply missing evidence, topic or model finish notice: %s", body)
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
	for range 2 {
		// The first "launch" selects the grant alias. The question itself must
		// match a live excerpt when this fixture uses local keyword retrieval.
		raw := fmt.Sprintf(`{"update_id":10,"message":{"message_id":9,"date":%d,"message_thread_id":44,"from":{"id":33},"chat":{"id":-100555111,"type":"supergroup"},"text":"/ask launch when is the launch?"}}`, time.Now().Unix())
		if polling {
			handled, err := as.RoutePollingAssistant(t.Context(), []byte(raw))
			if err != nil || !handled {
				t.Fatal("polling intake", handled, err)
			}
			continue
		}
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/assistant", strings.NewReader(raw))
		req.Header.Set(botapi.HeaderSecretToken, "assistant-test")
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("webhook %d", w.Code)
		}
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
