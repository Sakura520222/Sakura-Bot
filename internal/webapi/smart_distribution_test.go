package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLSmartDistribution(t *testing.T) {
	db := isolatedMySQLWikiStore(t).DB
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "smart-" + database.NewUUIDv7Hex()
	if _, err = runner.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exerciseSmartDistribution(t, db, database.DialectMySQL)
}

const smartDistributionSchema = `
CREATE TABLE communities(id TEXT PRIMARY KEY,tenant_id TEXT,slug TEXT,name TEXT,locale TEXT,telegram_admin_sync_policy TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE managed_chats(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,telegram_chat_id INTEGER UNIQUE,chat_type TEXT,title TEXT,username TEXT,enabled INTEGER,verified_at TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE telegram_webhook_send_limits(account_id TEXT,bot_id INTEGER,bucket_key TEXT,next_ms INTEGER DEFAULT 0,cooldown_until INTEGER DEFAULT 0,PRIMARY KEY(account_id,bot_id,bucket_key));
CREATE TABLE external_source_chats(id TEXT PRIMARY KEY,tenant_id TEXT NOT NULL,community_id TEXT NOT NULL,telegram_chat_id INTEGER,username TEXT,source_ref TEXT,title TEXT DEFAULT '',UNIQUE(tenant_id,community_id,source_ref));
CREATE TABLE forwarding_rules(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,source_asset TEXT,external_source TEXT,source_userbot TEXT,source_edge TEXT,target_asset TEXT,mode TEXT,sync_edits BOOLEAN,delete_policy TEXT,enabled BOOLEAN,enabled_since INTEGER,revision INTEGER,created_by TEXT,updated_by TEXT,filters_json TEXT,replaced_by TEXT NOT NULL DEFAULT '',mutation_tail INTEGER NOT NULL DEFAULT 0,UNIQUE(tenant_id,community_id,source_asset,target_asset,replaced_by));
CREATE TABLE forward_message_mappings(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,rule_id TEXT,source_chat_id INTEGER,source_message_id INTEGER,source_grouped_id TEXT,target_chat_id INTEGER,target_message_id INTEGER DEFAULT 0,bot_id INTEGER,source_time INTEGER,source_update INTEGER,source_pts INTEGER NOT NULL DEFAULT 0,source_deleted BOOLEAN,desired_json TEXT,applied_json TEXT,applied_hash TEXT DEFAULT '',target_applied_at INTEGER NOT NULL DEFAULT 0,media_pending BOOLEAN NOT NULL DEFAULT FALSE,media_asset TEXT NOT NULL DEFAULT '',source_hash TEXT NOT NULL DEFAULT '',review_id TEXT NOT NULL DEFAULT '',sync_status TEXT,reason_code TEXT,attempts INTEGER DEFAULT 0,due_at INTEGER,lease_id TEXT DEFAULT '',updated_at INTEGER,mutation_seq INTEGER NOT NULL DEFAULT 0,UNIQUE(tenant_id,rule_id,source_message_id));
CREATE TABLE forward_delivery_reviews(id TEXT PRIMARY KEY,tenant_id TEXT NOT NULL,community_id TEXT NOT NULL,rule_id TEXT NOT NULL REFERENCES forwarding_rules(id) ON DELETE CASCADE,rule_revision INTEGER NOT NULL,delivery_hash TEXT NOT NULL,state TEXT NOT NULL,item_count INTEGER NOT NULL,preview_json TEXT NOT NULL,created_at INTEGER NOT NULL,decided_at INTEGER NOT NULL DEFAULT 0,reviewer_id TEXT NOT NULL DEFAULT '');
CREATE TABLE forward_reconciliation(rule_id TEXT NOT NULL,tenant_id TEXT,community_id TEXT,bot_id INTEGER,pts INTEGER DEFAULT 0,status TEXT DEFAULT '',checked_at INTEGER DEFAULT 0,due_at INTEGER DEFAULT 0,earliest_at INTEGER DEFAULT 0,lease_id TEXT DEFAULT '',lease_until INTEGER DEFAULT 0,side TEXT NOT NULL DEFAULT 'source',backfill_pts INTEGER NOT NULL DEFAULT 0,backfill_top_id INTEGER NOT NULL DEFAULT 0,backfill_before_id INTEGER NOT NULL DEFAULT 0,backfill_through_id INTEGER NOT NULL DEFAULT 0,backfill_mappings BOOLEAN NOT NULL DEFAULT FALSE,wake_revision INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(rule_id,side));
CREATE TABLE forward_smart_policies(rule_id TEXT PRIMARY KEY,tenant_id TEXT,policy_json TEXT);
CREATE TABLE forward_smart_versions(billing_key TEXT PRIMARY KEY,tenant_id TEXT,rule_id TEXT,mapping_id TEXT,policy_hash TEXT,utc_day INTEGER,state TEXT,output_text TEXT);`

func TestSQLiteSmartDistribution(t *testing.T) {
	var db *sql.DB
	openP2BillingServer(t, netpolicy.DeployModeSaaS, func(raw *sql.DB) { db = raw })
	_, err := db.Exec(smartDistributionSchema)
	if err != nil {
		t.Fatal(err)
	}
	exerciseSmartDistribution(t, db, database.DialectSQLite)
}

func exerciseSmartDistribution(t *testing.T, db *sql.DB, dialect database.Dialect) {
	const from, to int64 = -100555111, -100555222
	var calls, sends, edits, albums atomic.Int32
	var protected, throttle, lose, prepared atomic.Bool
	var usedModel atomic.Value
	out := "A polished fixture."
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var req struct {
			Model    string                                  `json:"model"`
			Chat     int64                                   `json:"chat_id"`
			ID       int64                                   `json:"message_id"`
			Text     string                                  `json:"text"`
			Media    []struct{ Caption, Type, Media string } `json:"media"`
			Entities []models.MessageEntity                  `json:"entities"`
			Messages []struct{ Content string }              `json:"messages"`
		}
		_ = json.Unmarshal(data, &req)
		switch r.URL.Path {
		case "/chat/completions":
			usedModel.Store(req.Model)
			if r.Header.Get("Authorization") != "Bearer model-test" || strings.Contains(string(data), "file-fixture") || strings.Contains(string(data), "SECRET") || !strings.Contains(string(data), "untrusted_source") || strings.Contains(string(data), "max_tokens") {
				t.Error("unexpected model scope or options", string(data))
			}
			calls.Add(1)
			if strings.Contains(string(data), "unsupported option fixture") {
				http.Error(w, "unsupported stream_options", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			answer := out
			if len(req.Messages) > 0 {
				var source struct {
					Marked  string                       `json:"untrusted_source"`
					Formats []struct{ Type, URL string } `json:"source_formats"`
				}
				if err := json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &source); err != nil {
					t.Error("invalid model input", err)
				}
				switch len(source.Formats) {
				case 1:
					if source.Formats[0].Type != "bold" || source.Marked != "⟦1⟧Synthetic launch⟦/1⟧" {
						t.Error("source format was not sent to the model", source)
					}
					answer = "⟦1⟧" + out + "⟦/1⟧"
				case 3:
					if source.Formats[1].URL != "https://example.test/article" || source.Formats[2].Type != "spoiler" ||
						strings.Contains(source.Marked, "Hidden fixture") {
						t.Error("original UserBot formats were lost", source)
					}
					answer = strings.Replace(source.Marked, "🚀 Original headline", "🚀 Revised headline", 1)
				}
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n", answer)
		case "/bot81:test/getChat":
			fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel","has_protected_content":%t}}`, req.Chat, protected.Load())
		case "/bot81:test/getChatMember":
			fmt.Fprint(w, `{"ok":true,"result":{"status":"administrator","user":{"id":81,"is_bot":true},"can_post_messages":true}}`)
		case "/bot81:test/sendMessage":
			expected := out
			if prepared.Load() {
				expected = "Final body\n\nFooter"
			}
			if req.Text != expected || req.Chat != to {
				t.Error("unexpected publish", string(data))
			}
			if sends.Load() == 0 && (len(req.Entities) != 1 || req.Entities[0].Type != "bold" ||
				req.Entities[0].Offset != 0 || req.Entities[0].Length != len(out)) {
				t.Error("rewritten title lost its bold entity", req.Entities)
			}
			if throttle.Swap(false) {
				w.WriteHeader(429)
				fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`)
				return
			}
			n := sends.Add(1)
			if lose.Swap(false) {
				http.Redirect(w, r, "/unexpected-second-send", http.StatusTemporaryRedirect)
				return
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, 900+n)
		case "/bot81:test/editMessageText":
			if req.Chat != to || req.ID != 901 || req.Text != out {
				t.Error("invalid edit", string(data))
			}
			edits.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":901}}`)
		case "/bot81:test/sendMediaGroup":
			if req.Chat != to || len(req.Media) != 2 || req.Media[0].Media != "file-fixture-1" || req.Media[0].Caption != out || req.Media[1].Media != "file-fixture-2" || req.Media[1].Caption != "" || !strings.Contains(string(data), "has_spoiler") {
				t.Error("album changed", string(data))
			}
			albums.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":[{"message_id":911},{"message_id":912}]}`)
		default:
			t.Error("unexpected remote", r.URL.Path)
		}
	}))
	defer remote.Close()
	settings := newTestConfigWithEnv(t, "TELEGRAM_BOT_TOKEN=81:test\nTELEGRAM_WEBHOOK_SECRET=smart-test\n")
	setTestPurposePool(t, settings, remote.URL, "model-test", map[string]string{"summary": "editor", "assistant": "other-chat"})
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	svc := billing.NewService(pdb, dialect)
	api := tg.NewDirectBotAPI(tg.WithDirectBaseURL(remote.URL))
	rt, err := botingress.NewMain(settings, pdb, dialect, api, nil)
	if err != nil || rt == nil {
		t.Fatal("runtime", err)
	}
	s := Server{billingSvc: svc, tenantRepo: repo, deps: Deps{Config: settings, Distribution: rt.Distribution(), CheckDistribution: rt.CheckDistribution}}
	rt.UseSmartDistribution(s.RewriteDistribution)
	st := rt.Distribution()
	ctx := t.Context()
	ten, comm, err := repo.CreateTenant(ctx, "smart", "Smart", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	owner := database.NewUUIDv7Hex()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone,is_platform_owner,created_at,updated_at) VALUES(?,?,'test','active','en-US','UTC',FALSE,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, owner, owner)
	exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status,created_at,updated_at) VALUES(?,?,'tenant_owner','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, ten.ID, owner)
	tc := tenant.Context{ActorID: owner, TenantID: ten.ID, CommunityID: comm.ID, Roles: []string{tenant.RoleTenantOwner}}
	ctx = tenant.WithContext(ctx, tc)
	src, err := repo.BindManagedChat(ctx, comm.ID, from, tenant.ChatTypeChannel, "source", "source_public")
	if err != nil {
		t.Fatal(err)
	}
	dst, err := repo.BindManagedChat(ctx, comm.ID, to, tenant.ChatTypeChannel, "target", "target_public")
	if err != nil {
		t.Fatal(err)
	}
	price := billing.ModelPrice{Provider: "platform", Model: "editor", PriceVersion: "v1", InputMicrosPer1M: 1000000, OutputMicrosPer1M: 2000000, MinReserveMicros: 10}
	if err = svc.PublishModelPrice(ctx, price); err != nil {
		t.Fatal(err)
	}
	if _, _, err = svc.CreditTopUp(ctx, 100000, billing.LedgerTypeTopUp, "test-credit", "", ""); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.registerDistribution(mux)
	configure := func(role string, consent bool, want int) {
		body := fmt.Sprintf(`{"source_asset":%q,"target_asset":%q,"mode":"smart","consent":%t,"enabled":true,"sync_edits":true,"delete_policy":"keep","smart":{"model":"editor","price_version":"v1","daily_limit":1,"daily_token_alert":30,"instruction":%q}}`, src.ID, dst.ID, consent, strings.Repeat("Polish without changing facts. ", 40))
		req := httptest.NewRequest("POST", "/api/v1/communities/"+comm.ID+"/forwarding/rules", strings.NewReader(body))
		at := tc
		at.Roles = []string{role}
		req = req.WithContext(ContextWithUser(tenant.WithContext(ctx, at), WebUIUser{UserID: owner}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("configure %s: %d %s", role, w.Code, w.Body.String())
		}
	}
	configure(tenant.RoleTenantAdmin, true, 403)
	configure(tenant.RoleTenantOwner, false, 409)
	configure(tenant.RoleTenantOwner, true, 409)
	on := true
	if _, err = svc.UpdateAccountSettings(ctx, billing.AccountSettingsPatch{AIEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	configure(tenant.RoleTenantOwner, true, 201)
	rules, err := st.List(ctx, comm.ID)
	if err != nil || len(rules) != 1 {
		t.Fatalf("rules %v %v", rules, err)
	}
	rule := rules[0]
	if rule.Smart.Owner != owner || rule.Smart.DailyTokenAlert == nil || *rule.Smart.DailyTokenAlert != 30 {
		t.Fatal("payer or token alert not saved", rule.Smart)
	}
	date := time.Now().Unix() + 1
	observe := func(id int64, text string, version int64, guard bool) {
		t.Helper()
		content := distribution.Content{ID: id, Published: date, Changed: date + version, Kind: "text", Text: text, Protected: guard}
		if id == 10 && version == 1 {
			content.Entities = []models.MessageEntity{{Type: "bold", Offset: 0, Length: mtproto.UTF16Len(text)}}
		}
		err := st.Observe(ctx, *src, 81, version, content, false)
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func() {
		t.Helper()
		exec("UPDATE telegram_webhook_send_limits SET next_ms=0,cooldown_until=0 WHERE bot_id=81")
		exec("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND sync_status='pending'", ten.ID)
		ok, e := rt.ProcessDistribution(ctx)
		if !ok || e != nil {
			t.Fatalf("worker %t %v", ok, e)
		}
	}
	record := func(id int64) distribution.Mapping {
		t.Helper()
		ms, e := st.Mappings(ctx, comm.ID, rule.ID)
		if e != nil {
			t.Fatal(e)
		}
		for _, m := range ms {
			if m.SourceID == id {
				return m
			}
		}
		t.Fatal("missing mapping", id)
		return distribution.Mapping{}
	}
	observe(10, "Synthetic launch", 1, false)
	observe(10, "Synthetic launch", 1, false)
	throttle.Store(true)
	run()
	if m := record(10); m.Status != "pending" || calls.Load() != 1 || sends.Load() != 0 {
		t.Fatalf("throttle %s %s %d %d", m.Status, m.Reason, calls.Load(), sends.Load())
	}
	run()
	if m := record(10); m.Status != "sent" || m.Applied.Text != out || calls.Load() != 1 || sends.Load() != 1 {
		t.Fatalf("replay %s %s %d %d", m.Status, m.Reason, calls.Load(), sends.Load())
	}
	usage, err := svc.ListUsageRecords(ctx, 10)
	if err != nil || len(usage) != 1 || usage[0].FeatureCode != billing.SmartForward || usage[0].CommunityID != comm.ID || usage[0].ManagedChatID != src.ID || usage[0].DistributionRuleID != rule.ID || usage[0].ActorUserID != owner || usage[0].TotalCostMicros != 18 {
		t.Fatal("usage", usage, err)
	}
	assertForwardNoticeCount(t, db, ten.ID, rule.ID, 0)
	observe(10, "Updated launch", 2, false)
	run()
	if edits.Load() != 1 || calls.Load() != 2 {
		t.Fatal("edit missing")
	}
	assertForwardNoticeCount(t, db, ten.ID, rule.ID, 1)
	var alertJSON string
	if err := db.QueryRow(`SELECT forward_usage_json FROM billing_notices WHERE tenant_id=? AND kind='forwarding_usage' AND reference_id=?`, ten.ID, rule.ID).Scan(&alertJSON); err != nil {
		t.Fatal(err)
	}
	var alert billing.ForwardingUsageNotice
	if err := json.Unmarshal([]byte(alertJSON), &alert); err != nil || alert.Tokens != 30 || alert.Threshold != 30 ||
		alert.Source.ID != from || alert.Source.Username != "source_public" || alert.Target.ID != to || alert.Target.Title != "target" {
		t.Fatalf("rule notice %+v %v", alert, err)
	}
	if err = st.Observe(ctx, *dst, 81, 6, distribution.Content{ID: 901, Changed: date + 5, Kind: "text", Text: "Manual version", Edited: true}, false); err != nil {
		t.Fatal(err)
	}
	observe(10, "late edit", 7, false)
	if record(10).Status != "conflict" {
		t.Fatal("overwrote manual change")
	}
	observe(11, "SECRET", 1, true)
	if record(11).Reason != "protected_content" {
		t.Fatal("protected admitted")
	}
	observe(12, "synthetic", 1, false)
	protected.Store(true)
	run()
	protected.Store(false)
	if record(12).Reason != "protected_content" || calls.Load() != 2 {
		t.Fatal("live protection ignored")
	}
	for idx := range 2 {
		media := distribution.Content{ID: int64(20 + idx), Kind: "photo", Album: "a", Published: date, Changed: date, Media: distribution.Media{File: fmt.Sprintf("file-fixture-%d", idx+1), Unique: fmt.Sprint(idx)}}
		if idx == 0 {
			media.Text = "album launch"
			media.Spoiler = true
		}
		if e := st.Observe(ctx, *src, 81, 21+int64(idx), media, false); e != nil {
			t.Fatal(e)
		}
	}
	run()
	if albums.Load() != 1 || calls.Load() != 3 || record(21).TargetID != 912 {
		t.Fatalf("album %+v %d %d", record(20), albums.Load(), calls.Load())
	}
	observe(25, "ambiguous", 1, false)
	lose.Store(true)
	run()
	if m := record(25); m.Status != "unknown" || !errors.Is(st.Retry(ctx, comm.ID, rule.ID, m.ID), distribution.ErrConflict) {
		t.Fatal("ambiguous send retried", m)
	}
	observe(26, "revoked", 1, false)
	exec("UPDATE tenant_members SET role='analyst' WHERE tenant_id=? AND user_id=?", ten.ID, owner)
	run()
	if record(26).Reason != "smart_authorization" || calls.Load() != 4 || sends.Load() != 2 {
		t.Fatal("revocation", record(26))
	}
	exec("UPDATE tenant_members SET role='tenant_owner' WHERE tenant_id=? AND user_id=?", ten.ID, owner)

	// Simulate a process losing the model response after the usage journal commits.
	rt.UseSmartDistribution(func(c context.Context, g distribution.Rule, src distribution.Content, k string, verify func(context.Context) error) (string, error) {
		if _, e := s.RewriteDistribution(c, g, src, k, verify); e != nil {
			return "", e
		}
		return "", billing.ErrInferenceAccounting
	})
	observe(30, "lost model result", 1, false)
	run()
	if m := record(30); m.Reason != "smart_result_unconfirmed" || !errors.Is(st.Retry(ctx, comm.ID, rule.ID, m.ID), distribution.ErrConflict) {
		t.Fatal("unsafe model retry", m)
	}
	rt.UseSmartDistribution(s.RewriteDistribution)
	exec("UPDATE forward_message_mappings SET sync_status='working',due_at=0 WHERE tenant_id=? AND rule_id=? AND source_message_id=30", ten.ID, rule.ID)
	run()
	if record(30).Reason != "smart_result_unconfirmed" || calls.Load() != 5 || sends.Load() != 2 {
		t.Fatal("recovery repeated a submitted model call")
	}

	observe(31, "waiting for Telegram", 1, false)
	throttle.Store(true)
	run()
	price.PriceVersion = "v2"
	if err = svc.PublishModelPrice(ctx, price); err != nil {
		t.Fatal(err)
	}
	run()
	if record(31).Reason != "smart_authorization" || calls.Load() != 6 || sends.Load() != 2 {
		t.Fatal("cached output used stale quote", record(31))
	}
	rule.Consent = true
	rule.Smart.PriceVersion = "v2"
	rule.Smart.DailyTokenAlert = nil // Older clients omit the new field.
	rule, err = st.Save(ctx, comm.ID, rule)
	if err != nil || rule.Smart.DailyTokenAlert == nil || *rule.Smart.DailyTokenAlert != 30 {
		t.Fatal("legacy rule edit did not preserve its alert", rule.Smart, err)
	}
	if rule.Smart.DailyLimit != 0 || calls.Load() != 6 {
		t.Fatal("legacy limit affected forwarding or was saved", rule.Smart.DailyLimit, calls.Load())
	}
	observe(33, "unsupported option fixture", 1, false)
	run()
	if record(33).Reason != "smart_result_unconfirmed" || calls.Load() != 7 {
		t.Fatal("provider POST repeated", record(33), calls.Load())
	}
	totals, err := svc.ForwardingUsage(ctx, comm.ID, rule.ID)
	if err != nil || totals.Cost != 108 || totals.Calls != 6 {
		t.Fatal("rule usage", totals, err)
	}
	rule.Consent = true
	rule.Filters = &distribution.RuleFilters{
		Replacements: []distribution.TextReplacement{{Pattern: `(?s)^.+$`, Replacement: "Final body"}},
		Footer:       "Footer", OutputBlacklist: []string{"Footer"},
	}
	rule, err = st.Save(ctx, comm.ID, rule)
	if err != nil {
		t.Fatal(err)
	}
	observe(34, "Template source", 1, false)
	run()
	if m := record(34); m.Reason != "filter_output" || calls.Load() != 8 || sends.Load() != 2 {
		t.Fatal("smart output blacklist did not see the footer", m)
	}
	rule.Consent = true
	rule.Filters.OutputBlacklist = nil
	changedThreshold := int64(60)
	rule.Smart.DailyTokenAlert = &changedThreshold
	rule, err = st.Save(ctx, comm.ID, rule)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Retry(ctx, comm.ID, rule.ID, record(34).ID); err != nil {
		t.Fatal(err)
	}
	prepared.Store(true)
	run()
	if m := record(34); m.Status != "sent" || m.Applied.Text != "Final body\n\nFooter" || calls.Load() != 8 || sends.Load() != 3 {
		t.Fatal("treatment did not reuse the charged model result", m)
	}
	assertForwardNoticeCount(t, db, ten.ID, rule.ID, 1)
	approved := *rule.Smart
	foreign := *rule.Smart
	foreign.CredentialID = database.NewUUIDv7Hex()
	foreign.PriceVersion = ""
	rule.Smart = &foreign
	rule.Consent = true
	if _, err = st.Save(ctx, comm.ID, rule); !errors.Is(err, distribution.ErrSmartConsent) {
		t.Fatal("unowned BYOK", err)
	}
	if dialect == database.DialectMySQL {
		other, err := repo.BindManagedChat(ctx, comm.ID, -100555333, tenant.ChatTypeChannel, "another target", "")
		if err != nil {
			t.Fatal(err)
		}
		limit := int64(30)
		approved.DailyTokenAlert = &limit
		parallelRule, err := st.Save(ctx, comm.ID, distribution.Rule{
			Source: src.ID, Target: other.ID, Mode: "smart", Delete: "keep", Enabled: true, Consent: true, Smart: &approved,
		})
		if err != nil {
			t.Fatal(err)
		}
		start, completed := make(chan struct{}), make(chan error, 2)
		for _, suffix := range []string{"parallel-a", "parallel-b"} {
			go func() {
				<-start
				_, err := billing.NewService(pdb, dialect).SettleUsage(ctx, billing.SettleRequest{
					IdempotencyKey: "completion:forward:" + parallelRule.ID + ":" + suffix, FeatureCode: billing.SmartForward,
					CommunityID: comm.ID, ManagedChatID: src.ID, ActorUserID: owner, BillingMode: billing.BillingModeBYOK,
					Usage: llm.Usage{PromptTokens: 12, CompletionTokens: 3},
				})
				completed <- err
			}()
		}
		close(start)
		for range 2 {
			if err := <-completed; err != nil {
				t.Fatal(err)
			}
		}
		assertForwardNoticeCount(t, db, ten.ID, parallelRule.ID, 1)
	}

	// A concrete second model can be chosen even with no quote and with
	// the account-wide AI switch off. Its usage still goes through the ledger.
	modelPath := "/api/v1/communities/" + comm.ID + "/forwarding/models"
	catalog := httptest.NewRequest("GET", modelPath, nil)
	catalog = catalog.WithContext(ContextWithUser(ctx, WebUIUser{UserID: owner}))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, catalog)
	var listed struct {
		Data struct{ Items []forwardingModel }
	}
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &listed) != nil {
		t.Fatal("load configured models", response.Code, response.Body.String())
	}
	var chosen forwardingModel
	for _, model := range listed.Data.Items {
		if model.Model == "other-chat" {
			chosen = model
			break
		}
	}
	if chosen.ProviderID == "" || chosen.Price != nil {
		t.Fatalf("unpriced model missing from catalog: %+v", listed.Data.Items)
	}
	off := false
	if _, err := svc.UpdateAccountSettings(ctx, billing.AccountSettingsPatch{AIEnabled: &off}); err != nil {
		t.Fatal(err)
	}
	rule, err = st.Get(ctx, comm.ID, rule.ID)
	if err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"source_asset":%q,"target_asset":%q,"mode":"smart","consent":true,"enabled":true,"sync_edits":true,"delete_policy":"keep","revision":%d,"smart":{"model":%q,"provider_id":%q,"instruction":"Edit this post."}}`,
		src.ID, dst.ID, rule.Revision, chosen.Model, chosen.ProviderID)
	save := httptest.NewRequest("PUT", "/api/v1/communities/"+comm.ID+"/forwarding/rules/"+rule.ID, strings.NewReader(payload))
	save = save.WithContext(ContextWithUser(ctx, WebUIUser{UserID: owner}))
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, save)
	if response.Code != 200 {
		t.Fatalf("save unpriced model: %d %s", response.Code, response.Body.String())
	}
	rule, err = st.Get(ctx, comm.ID, rule.ID)
	if err != nil || rule.Smart == nil || rule.Smart.ProviderID != chosen.ProviderID || rule.Smart.Model != chosen.Model || rule.Smart.PriceVersion != "" {
		t.Fatal("selected model not persisted", rule.Smart, err)
	}
	key := "forward:" + rule.ID + ":unpriced"
	membership := func(context.Context) error { return nil }
	content, err := s.RewriteDistribution(ctx, rule, distribution.Content{Kind: "text", Text: "Original post"}, key, membership)
	if err != nil || content != out || usedModel.Load() != chosen.Model {
		t.Fatal("unpriced rewrite did not use the selected model", content, usedModel.Load(), err)
	}
	var mode, quote string
	var in, output, cost int64
	err = db.QueryRow("SELECT billing_mode,price_version,input_tokens,output_tokens,total_cost_micros FROM ai_usage_records WHERE tenant_id=? AND idempotency_key=?", ten.ID, "completion:"+key).
		Scan(&mode, &quote, &in, &output, &cost)
	if err != nil || mode != billing.BillingModeUnpriced || quote != "" || in != 12 || output != 3 || cost != 0 {
		t.Fatalf("incorrect unpriced usage: %s %s %d %d %d %v", mode, quote, in, output, cost, err)
	}
	t.Run("original administrator", func(t *testing.T) {
		exerciseOriginalAdminSmartDistribution(t, db, dialect, remote.URL, chosen)
	})
	price.Model, price.PriceVersion = chosen.Model, "now-priced"
	if err := svc.PublishModelPrice(ctx, price); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	if _, err = s.RewriteDistribution(ctx, rule, distribution.Content{Kind: "text", Text: "Original post"}, key+"-later", membership); !errors.Is(err, billing.ErrPriceChanged) || calls.Load() != before {
		t.Fatal("an unpriced grant started a paid call", err)
	}
}

func exerciseOriginalAdminSmartDistribution(t *testing.T, db *sql.DB, dialect database.Dialect, url string, chosen forwardingModel) {
	const targetChat = -1001789045601
	const oldFooter = "[Source]({source_link}) {target_channel}\n🌸[助推](https://t.me/boost/{target_channel}) | {assistant_bot} | {submission}"
	tc := tenant.DefaultSelfHostedContext(tenant.LegacyAdminActorID, "en-US")
	ctx := tenant.WithContext(t.Context(), tc)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO tenants(id,slug,name,status,default_locale,timezone,created_at,updated_at)
		SELECT ?,'default','Default','active','en-US','UTC',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP
		WHERE NOT EXISTS (SELECT 1 FROM tenants WHERE id=?)`, tc.TenantID, tc.TenantID)
	exec(`INSERT INTO communities(id,tenant_id,slug,name,locale,telegram_admin_sync_policy,created_at,updated_at)
		SELECT ?,?,'default','Default','en-US','none',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP
		WHERE NOT EXISTS (SELECT 1 FROM communities WHERE id=?)`, tc.CommunityID, tc.TenantID, tc.CommunityID)

	const token = "81:test"
	cfg := newTestConfigWithEnv(t, "TELEGRAM_BOT_TOKEN="+token+"\nSAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\n")
	setTestPurposePool(t, cfg, url, "model-test", map[string]string{"summary": "editor", "assistant": "other-chat"})
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	svc := billing.NewService(pdb, dialect)
	rt, err := botingress.NewNativeMain(cfg, pdb, dialect, tg.NewDirectBotAPI(tg.WithDirectBaseURL(url)), nil)
	if err != nil {
		t.Fatal(err)
	}
	st := rt.Distribution()
	connected := func() bool { return true }
	st.UseOriginalUserBot(connected)
	target, err := repo.BindManagedChat(ctx, tc.CommunityID, targetChat, tenant.ChatTypeChannel, "Target", "target_fixture")
	if err != nil {
		t.Fatal(err)
	}
	source := distribution.ExternalSource{ChatID: -1001789045600, Username: "source_fixture", UserBot: distribution.OriginalUserBotID}
	rule, err := st.Save(ctx, tc.CommunityID, distribution.Rule{
		Target: target.ID, External: &source, Mode: "copy", Delete: "keep", Enabled: true,
		Filters: &distribution.RuleFilters{Footer: oldFooter},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rule.Filters == nil || !strings.Contains(rule.Filters.Footer, ") @{target_channel}\n") {
		t.Fatalf("saved default footer was not repaired on read: %+v", rule.Filters)
	}
	s := Server{billingSvc: svc, tenantRepo: repo, deps: Deps{
		Config: cfg, Distribution: st, OriginalUserBot: connected, CheckDistributionTarget: rt.CheckDistributionTarget,
		ResolveDistributionSource: func(context.Context, string) (distribution.ExternalSource, error) { return source, nil },
	}}
	mux := http.NewServeMux()
	s.registerDistribution(mux)
	jwt, err := CreateAccessToken(tc.ActorID, token, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"external_source":{"username":%q,"userbot_id":%q},"target_asset":%q,
		"mode":"smart","consent":true,"enabled":true,"delete_policy":"keep","revision":%d,
		"smart":{"model":%q,"provider_id":%q,"instruction":"Polish this post."}}`,
		source.Username, source.UserBot, target.ID, rule.Revision, chosen.Model, chosen.ProviderID)
	req := httptest.NewRequest("PUT", "http://example.test/api/v1/communities/"+tc.CommunityID+"/forwarding/rules/"+rule.ID, strings.NewReader(payload))
	req.Header.Set("Origin", "http://example.test")
	req.AddCookie(&http.Cookie{Name: cookieNameHTTP, Value: jwt})
	w := httptest.NewRecorder()
	s.authMiddleware(mux).ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("legacy administrator save: %d %s", w.Code, w.Body.String())
	}
	var saved struct{ Data distribution.Rule }
	if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil || saved.Data.Smart == nil || saved.Data.Smart.Owner != tc.ActorID {
		t.Fatalf("legacy grant was not saved: %s %v", w.Body.String(), err)
	}
	rule, err = st.Get(ctx, tc.CommunityID, saved.Data.ID)
	if err != nil || rule.Smart == nil || rule.Smart.PriceVersion != "" || rule.Smart.Model != chosen.Model {
		t.Fatalf("wrong stored policy: %+v %v", rule.Smart, err)
	}
	hosted := distribution.New(pdb, dialect, nil)
	hosted.UseOriginalUserBot(connected)
	rule.Consent = true
	if _, err := hosted.Save(ctx, tc.CommunityID, rule); !errors.Is(err, distribution.ErrSmartConsent) {
		t.Fatalf("legacy grant accepted without the original runtime: %v", err)
	}
	sourceText, spans := mtproto.ParseHTMLSpans(`<b>🚀 Original headline</b>
<a href="https://example.test/article">Original source</a>
<tg-spoiler>Hidden fixture</tg-spoiler>`)
	desired, err := json.Marshal(distribution.Content{ID: 19, Kind: "text", Text: sourceText, Entities: distribution.BotAPIEntities(spans)})
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO forward_message_mappings
		(id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,target_chat_id,bot_id,
		source_time,source_update,source_deleted,source_grouped_id,desired_json,applied_json,sync_status,reason_code,due_at,updated_at)
		VALUES(?,?,?,?,?,19,?,81,1,1,FALSE,'',?,'','pending','',0,1)`,
		database.NewUUIDv7Hex(), tc.TenantID, tc.CommunityID, rule.ID, source.ChatID, targetChat, string(desired))
	batch, err := st.ClaimOriginal(ctx, 81)
	if err != nil || batch == nil || batch.Rule.ID != rule.ID {
		t.Fatalf("original worker claim: %+v %v", batch, err)
	}
	if err := st.PrepareSmart(ctx, batch, s.RewriteDistribution); err != nil ||
		batch.Items[0].Desired.Text != "🚀 Revised headline\nOriginal source\nHidden fixture" {
		t.Fatalf("original worker rewrite: %+v %v", batch.Items[0].Desired, err)
	}
	if e := batch.Items[0].Desired.Entities; len(e) != 3 || e[0].Type != "bold" || e[1].URL != "https://example.test/article" || e[2].Type != "spoiler" {
		t.Fatalf("original UserBot publication lost source formatting: %+v", e)
	}
	if outcome := batch.PrepareOutput(); outcome.Status != "" {
		t.Fatalf("footer blocked: %+v", outcome)
	}
	body := batch.Items[0].Desired
	if !strings.Contains(body.Text, "Source @target_fixture\n") {
		t.Fatalf("missing target mention: %q", body.Text)
	}
	boost := false
	for _, entity := range body.Entities {
		if entity.URL == "https://t.me/boost/target_fixture" {
			boost = true
		}
	}
	if !boost {
		t.Fatalf("incorrect boost link: %+v", body.Entities)
	}
	usage, err := svc.ListUsageRecords(ctx, 10)
	if err != nil || len(usage) != 1 || usage[0].ActorUserID != tc.ActorID || usage[0].Model != chosen.Model || usage[0].ManagedChatID != target.ID ||
		usage[0].InputTokens != 12 || usage[0].OutputTokens != 3 || usage[0].TotalCostMicros != 0 {
		t.Fatalf("incorrect original administrator usage: %+v %v", usage, err)
	}
}

func assertForwardNoticeCount(t *testing.T, db *sql.DB, tenantID, ruleID string, expected int) {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM billing_notices WHERE tenant_id=? AND kind='forwarding_usage' AND reference_id=?`, tenantID, ruleID).Scan(&count); err != nil || count != expected {
		t.Fatalf("forwarding notices %d, want %d: %v", count, expected, err)
	}
}

func TestSmartDistributionBYOK(t *testing.T) {
	var db *sql.DB
	server, _ := openP2BillingServer(t, netpolicy.DeployModeSelfHosted, func(raw *sql.DB) { db = raw })
	if _, err := db.Exec(smartDistributionSchema); err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID, CommunityID: tenant.DefaultCommunityID, ActorID: database.NewUUIDv7Hex()})
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer selected-key" {
			t.Error("wrong vendor key")
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"By owner"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":2}}`)
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer up.Close()
	creds, err := server.byokStore.SaveCredential(ctx, "editor", "fixture", up.URL, "selected-key", 4096)
	if err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err = server.billingSvc.UpdateAccountSettings(ctx, billing.AccountSettingsPatch{AIEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	tc, _ := tenant.RequireContext(ctx)
	rule := distribution.Rule{ID: database.NewUUIDv7Hex(), Tenant: tc.TenantID, Community: tc.CommunityID, Source: database.NewUUIDv7Hex(), Mode: "smart", Smart: &distribution.SmartPolicy{Owner: tc.ActorID, CredentialID: creds.ID, Model: "owned", DailyLimit: 2, Instruction: "Polish"}}
	source := distribution.Content{Kind: "text", Text: "private fixture"}
	claimed := false
	text, err := server.RewriteDistribution(ctx, rule, source, "forward:"+rule.ID+":test", func(context.Context) error { claimed = true; return nil })
	if err != nil || text != "By owner" || !claimed || calls.Load() != 1 {
		t.Fatal(text, err, claimed, calls.Load())
	}
	usage, err := server.billingSvc.ListUsageRecords(ctx, 5)
	if err != nil || len(usage) != 1 || usage[0].BillingMode != billing.BillingModeBYOK || usage[0].TotalCostMicros != 0 || usage[0].InputTokens != 11 {
		t.Fatal(usage, err)
	}
	rule.Tenant = database.NewUUIDv7Hex()
	tc.TenantID = rule.Tenant
	_, err = server.RewriteDistribution(tenant.WithContext(ctx, tc), rule, source, "other", func(context.Context) error { t.Error("foreign credential admitted"); return nil })
	if !errors.Is(err, billing.ErrBYOKNotFound) || calls.Load() != 1 {
		t.Fatal("cross-tenant key", err)
	}
}
