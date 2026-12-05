// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

const assistantFixture = `
CREATE TABLE tenant_custom_bots(id TEXT,bot_id INTEGER);
CREATE TABLE model_prices(id TEXT,provider TEXT,model TEXT,active BOOLEAN,created_at TEXT,price_version TEXT);
CREATE TABLE assistant_group_grants(tenant_id TEXT,community_id TEXT,group_asset TEXT,source_asset TEXT,alias_name TEXT,version TEXT,channel_version TEXT,audience TEXT,ask_enabled BOOLEAN,summary_enabled BOOLEAN,price_version TEXT,updated_by TEXT,updated_at INTEGER,PRIMARY KEY(tenant_id,community_id,group_asset,alias_name));
CREATE TABLE assistant_request_windows(tenant_id TEXT,bot_id INTEGER,actor_id INTEGER,minute INTEGER,used INTEGER,PRIMARY KEY(tenant_id,bot_id,actor_id,minute));
CREATE TABLE assistant_replies(tenant_id TEXT,bot_id INTEGER,update_id INTEGER,chunks TEXT,evidence TEXT,next_part INTEGER,expires_at INTEGER,billing_call_id TEXT,PRIMARY KEY(tenant_id,bot_id,update_id));
CREATE TABLE assistant_reply_parts(tenant_id TEXT,bot_id INTEGER,update_id INTEGER,part_number INTEGER,part_count INTEGER,part_text TEXT,PRIMARY KEY(tenant_id,bot_id,update_id,part_number),FOREIGN KEY(tenant_id,bot_id,update_id) REFERENCES assistant_replies(tenant_id,bot_id,update_id) ON DELETE CASCADE);
CREATE TABLE billing_exposures(id TEXT PRIMARY KEY,tenant_id TEXT,idempotency_key TEXT,model TEXT,reserved_micros INTEGER,status TEXT,expires_at TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE billing_inference_calls(id TEXT PRIMARY KEY,tenant_id TEXT,billing_mode TEXT,provider TEXT,model TEXT,state TEXT,retry_at TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE private_channel_ai_settings(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,version TEXT,assistant_enabled BOOLEAN,summary_enabled BOOLEAN,model TEXT,credential_id TEXT,PRIMARY KEY(tenant_id,community_id,managed_chat_id));
CREATE TABLE platform_users(id TEXT PRIMARY KEY,username TEXT,display_name TEXT,status TEXT,locale TEXT,timezone TEXT,is_platform_owner BOOLEAN,created_at TEXT,updated_at TEXT);
CREATE TABLE tenant_members(tenant_id TEXT,user_id TEXT,role TEXT,status TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE team_community_grants(tenant_id TEXT,community_id TEXT,user_id TEXT,role TEXT);
`

type modelFixture func(context.Context, AssistantGrant, string, string, string, func(context.Context) error, AssistantReplyCheckpoint) error

func (f modelFixture) CheckTelegramSource(context.Context, int64) error { return nil }
func (f modelFixture) AnswerTelegram(c context.Context, g AssistantGrant, op, p, k string, v func(context.Context) error, checkpoint AssistantReplyCheckpoint) error {
	return f(c, g, op, p, k, v, checkpoint)
}

func TestHostedAssistantAndFairDispatch(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "assistant.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA foreign_keys=ON;" + sqliteSchema + assistantFixture); err != nil {
		t.Fatal(err)
	}
	exerciseAssistant(t, db, database.DialectSQLite)
}
func TestMySQLHostedAssistantAndFairDispatch(t *testing.T) { withMySQLIngress(t, exerciseAssistant) }

func exerciseAssistant(t *testing.T, db *sql.DB, d database.Dialect) {
	const groupID int64 = -1004011201
	const channelID int64 = -1004011202
	var sends, modelCalls atomic.Int32
	var kicked, flood atomic.Bool
	var last atomic.Value
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Chat    int64  `json:"chat_id"`
			User    int64  `json:"user_id"`
			Text    string `json:"text"`
			Protect bool   `json:"protect_content"`
			Topic   int    `json:"message_thread_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		switch r.URL.Path {
		case "/bot43:assistant/getChatMember":
			if b.Chat != groupID {
				t.Error("arbitrary Telegram chat probed")
			}
			status := "member"
			if b.User == 43 || b.User == 55 {
				status = "administrator"
			}
			if b.User == 66 && kicked.Load() {
				status = "left"
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"status":%q,"user":{"id":%d,"is_bot":%t},"can_manage_chat":true,"can_delete_messages":true}}`, status, b.User, b.User == 43)
		case "/bot43:assistant/sendMessage":
			if !b.Protect || b.Chat != groupID && b.Chat != 55 {
				t.Error("incorrect outbound target")
			}
			if flood.Swap(false) {
				w.WriteHeader(429)
				fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":2}}`)
				return
			}
			sends.Add(1)
			last.Store(b.Text)
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":100}}`)
		case "/bot43:assistant/getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":43,"is_bot":true,"username":"SakuraAssistantBot"}}`)
		default:
			t.Errorf("unexpected method %s", r.URL.Path)
		}
	}))
	defer fake.Close()
	tmp := t.TempDir()
	env := filepath.Join(tmp, ".env")
	if err := os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=42:main\nTELEGRAM_WEBHOOK_SECRET=main-secret\nHOSTED_ASSISTANT_BOT_TOKEN=43:assistant\nASSISTANT_WEBHOOK_SECRET=assistant-secret\nASSISTANT_WEBHOOK_PUBLIC_URL=\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(env, filepath.Join(tmp, "config.json"))
	r, err := NewAssistant(cfg, database.NewPlatformDB(db), d, tg.NewDirectBotAPI(tg.WithDirectBaseURL(fake.URL)), nil)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Now().Add(time.Minute)
	r.now = func() time.Time { return clock }
	ctx := t.Context()
	ten, co, err := r.repo.CreateTenant(ctx, "asst", "Assistant", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	actor := database.NewUUIDv7Hex()
	tc := tenant.WithContext(ctx, tenant.Context{TenantID: ten.ID, CommunityID: co.ID, ActorID: actor, Roles: []string{tenant.RoleTenantOwner}})
	group, err := r.repo.BindManagedChat(tc, co.ID, groupID, tenant.ChatTypeSupergroup, "group", "")
	if err != nil {
		t.Fatal(err)
	}
	channel, err := r.repo.BindManagedChat(tc, co.ID, channelID, tenant.ChatTypeChannel, "source", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.archive.SetEnabled(tc, *channel, true); err != nil {
		t.Fatal(err)
	}
	if err = r.archive.Apply(tc, *channel, 1, []knowledgearchive.Mutation{{ProtectionKnown: true, MessageID: 1, Text: "synthetic source", PublishedAt: clock.Unix()}}); err != nil {
		t.Fatal(err)
	}
	policy, err := r.archive.SetChannelAI(tc, *channel, knowledgearchive.ChannelAISettings{Summary: true, Assistant: true, Model: "fixture", CredentialID: database.NewUUIDv7Hex()})
	if err != nil {
		t.Fatal(err)
	}
	// Platform registration and Telegram admin status are independent facts.
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
	_, err = db.Exec(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone,is_platform_owner,created_at,updated_at) VALUES(?,?,'fixture','active','ja-JP','UTC',FALSE,?,?)`, actor, "u-"+actor, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if d == database.DialectMySQL {
		_, err = db.Exec(`INSERT INTO user_identities(id,user_id,provider,subject,created_at,updated_at) VALUES(?,?,'telegram_oidc','55',?,?)`, database.NewUUIDv7Hex(), actor, now, now)
	} else {
		_, err = db.Exec(`INSERT INTO user_identities(user_id,provider,subject) VALUES(?,'telegram_oidc','55')`, actor)
	}
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status,created_at,updated_at) VALUES(?,?,'tenant_owner','active',?,?)`, ten.ID, actor, now, now)
	if err != nil {
		t.Fatal(err)
	}
	grant := AssistantGrant{Alias: "news", Source: channel.ID, Audience: "members", Ask: true, Summary: true, ChannelVersion: policy.Version}
	if err = r.SaveAssistantGrant(tc, *group, grant, false); err != nil {
		t.Fatal(err)
	}
	grants, err := r.AssistantGrants(tc, *group)
	if err != nil || len(grants) != 1 || !grants[0].Current {
		t.Fatalf("grant %v %v", grants, err)
	}
	grant = grants[0]
	var during func()
	wantLocale := i18n.LangEnUS
	r.UseAssistantEngine(modelFixture(func(c context.Context, g AssistantGrant, op, p, k string, verify func(context.Context) error, checkpoint AssistantReplyCheckpoint) error {
		current, _ := tenant.FromContext(c)
		if current.TenantID != ten.ID || g.Source != channel.ID || !strings.HasPrefix(k, "tg-assistant-43-") {
			t.Fatal("incorrect billed scope")
		}
		if current.Locale != wantLocale || g.Locale != wantLocale {
			t.Fatalf("unexpected reply locales context=%s grant=%s want=%s", current.Locale, g.Locale, wantLocale)
		}
		if err := verify(c); err != nil {
			return err
		}
		modelCalls.Add(1)
		sources, err := r.archive.ChannelSources(c, *channel, policy.Version, op == "ask", 4, nil)
		if err != nil {
			return err
		}
		if during != nil {
			cb := during
			during = nil
			cb()
		}
		id := database.NewUUIDv7Hex()
		now := clock.UTC().Format("2006-01-02 15:04:05.000000")
		return r.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
			if _, err := tx.ExecContext(c, `INSERT INTO billing_exposures(id,tenant_id,idempotency_key,model,reserved_micros,status,expires_at,created_at,updated_at)
				VALUES(?,?,?,'fixture',0,'settled',?,?,?)`, id, current.TenantID, "completion:"+k, now, now, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(c, `INSERT INTO billing_inference_calls(id,tenant_id,billing_mode,provider,model,state,retry_at,created_at,updated_at)
				VALUES(?,?,'byok','fixture','fixture','settled',?,?,?)`, id, current.TenantID, now, now, now); err != nil {
				return err
			}
			return checkpoint(c, tx, id, "answer [1] https://t.me/c/4011202/1", sources)
		})
	}))
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
	submit := func(id, user, chat int64, typ, txt, extra, secret string) int {
		raw := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":%d,"chat":{"id":%d,"type":%q},"from":{"id":%d},"text":%q%s}}`, id, id, clock.Unix(), chat, typ, user, txt, extra)
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/assistant", strings.NewReader(raw))
		req.Header.Set(botapi.HeaderSecretToken, secret)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w.Code
	}
	in := func(id, actor int64, txt string) {
		t.Helper()
		if n := submit(id, actor, groupID, "supergroup", txt, "", "assistant-secret"); n != 200 {
			t.Fatalf("receive %d", n)
		}
	}
	process := func() {
		t.Helper()
		ok, err := r.ProcessOne(ctx)
		if !ok || err != nil {
			t.Fatalf("process %v %v", ok, err)
		}
		clock = clock.Add(4 * time.Second)
	}
	state := func(id int64) string {
		var v string
		if err := db.QueryRow("SELECT status FROM telegram_webhook_inbox WHERE account_id='assistant' AND bot_id=43 AND update_id=?", id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if submit(1, 66, groupID, "supergroup", "/ask news test", "", "main-secret") != 401 {
		t.Fatal("main secret routed to assistant")
	}
	in(1, 66, "/ask@SakuraAssistantBot news question")
	in(1, 66, "/ask news question")
	flood.Store(true)
	process()
	if state(1) != "pending" || modelCalls.Load() != 1 {
		t.Fatal("429 lost durable answer")
	}
	process()
	if sends.Load() != 1 || modelCalls.Load() != 1 || state(1) != "done" {
		t.Fatal("reply retry reinvoked model")
	}
	in(2, 66, "/summary news")
	process()
	if state(2) != "rejected" || modelCalls.Load() != 1 {
		t.Fatal("ordinary member obtained administrator summary")
	}
	if submit(3, 55, 55, "private", "/summary "+formatID(groupID)+" news", "", "assistant-secret") != 200 {
		t.Fatal("DM intake")
	}
	wantLocale = i18n.LangJaJP
	process()
	wantLocale = i18n.LangEnUS
	if state(3) != "done" || modelCalls.Load() != 2 {
		t.Fatal("linked admin DM")
	}
	if submit(4, 77, 77, "private", "/ask "+formatID(groupID)+" news request", "", "assistant-secret") != 200 || state(4) != "ignored" {
		t.Fatal("unlinked private actor")
	}
	_ = submit(5, 66, groupID, "supergroup", "/ask news text", `,"sender_chat":{"id":-99}`, "assistant-secret")
	if state(5) != "ignored" {
		t.Fatal("anonymous identity")
	}
	clock = clock.Add(time.Minute)
	in(6, 66, "/ask news delayed")
	during = func() { kicked.Store(true) }
	process()
	if state(6) != "rejected" || sends.Load() != 2 {
		t.Fatal("revoked group member received evidence")
	}
	kicked.Store(false)
	in(7, 66, "/ask news revoked")
	during = func() {
		if err := r.SaveAssistantGrant(tc, *group, grant, true); err != nil {
			t.Fatal(err)
		}
	}
	process()
	if state(7) != "rejected" || sends.Load() != 2 {
		t.Fatal("revoked grant leaked reply")
	}
	in(8, 55, "/help")
	process()
	if state(8) != "done" || last.Load() != i18n.TLang(i18n.LangEnUS, "assistant.help", nil) {
		t.Fatal("group help did not use the community language")
	}
	if submit(9, 55, 55, "private", "/help "+formatID(groupID), "", "assistant-secret") != 200 {
		t.Fatal("private help intake")
	}
	process()
	if state(9) != "done" || last.Load() != i18n.TLang(i18n.LangJaJP, "assistant.help", nil) {
		t.Fatal("private help did not use the linked user's language")
	}
	grant.Version = ""
	if err := r.SaveAssistantGrant(tc, *group, grant, false); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	beforeModels := modelCalls.Load()
	in(10, 66, "/search news synthetic")
	process()
	if state(10) != "done" || last.Load() != i18n.TLang(i18n.LangEnUS, "assistant.index_unavailable", nil) {
		t.Fatal("disabled index search did not produce the unavailable notice")
	}
	var indexCalls int
	indexRevision := int64(1)
	r.UseAssistantIndexSearch(func(c context.Context, g AssistantGrant, query string, limit int) ([]knowledgearchive.Source, int64, error) {
		indexCalls++
		scope, _ := tenant.FromContext(c)
		if scope.TenantID != ten.ID || scope.CommunityID != co.ID || g.Source != channel.ID ||
			query != "synthetic" || limit != assistantIndexLimit {
			t.Fatalf("incorrect index search scope: %+v, grant=%s, query=%q", scope, g.Source, query)
		}
		sources, err := r.archive.ChannelSources(c, *channel, policy.Version, true, limit, nil)
		return sources, indexRevision, err
	}, func(_ context.Context, tx *database.TenantTx, g AssistantGrant, revision int64) error {
		if tx.TenantID() != ten.ID || g.Source != channel.ID || g.SourceChat != channelID {
			t.Fatalf("incorrect index delivery scope: %+v", g)
		}
		if revision != indexRevision {
			return ErrAssistantGrant
		}
		return nil
	})
	in(11, 66, "/search@SakuraAssistantBot news synthetic")
	in(11, 66, "/search news synthetic")
	flood.Store(true)
	process()
	if state(11) != "pending" || indexCalls != 1 {
		t.Fatal("index reply was not durably saved before retry")
	}
	process()
	searchReply, _ := last.Load().(string)
	if state(11) != "done" || indexCalls != 1 || modelCalls.Load() != beforeModels ||
		!strings.Contains(searchReply, "synthetic source") || !strings.Contains(searchReply, "https://t.me/c/") {
		t.Fatal("index search retried or called the model, or did not return a verified source")
	}
	in(12, 66, "/search news synthetic")
	flood.Store(true)
	beforeSend := sends.Load()
	process()
	if state(12) != "pending" || indexCalls != 2 {
		t.Fatal("index reply did not enter retry before enrollment changed")
	}
	indexRevision++
	process()
	if state(12) != "rejected" || indexCalls != 2 || sends.Load() != beforeSend {
		t.Fatal("saved index reply was delivered after the enrollment revision changed")
	}
	clock = clock.Add(time.Minute)
	var planned, searched int
	r.UseAssistantPublicAIPlanner(func(c context.Context, q, key string, authorize func(context.Context) error, checkpoint AssistantPublicAIPlanCheckpoint) error {
		planned++
		payer, _ := tenant.FromContext(c)
		if payer.TenantID != ten.ID || payer.CommunityID != co.ID || payer.ActorID != actor || q != "raw keywords" || key != "tg-assistant-43-15" {
			t.Fatalf("wrong public planner payer: %+v, query=%q, key=%q", payer, q, key)
		}
		if err := authorize(c); err != nil {
			return err
		}
		id := database.NewUUIDv7Hex()
		return r.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
			if _, err := tx.ExecContext(c, `INSERT INTO billing_exposures(id,tenant_id,idempotency_key,model,reserved_micros,status,expires_at,created_at,updated_at)
				VALUES(?,?,?,'fixture',5000,'open',?,?,?)`, id, payer.TenantID, billing.TelegramPublicSearchPlanLedgerKey(key), now, now, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(c, `INSERT INTO billing_inference_calls(id,tenant_id,billing_mode,provider,model,state,retry_at,created_at,updated_at)
				VALUES(?,?,'platform','fixture','fixture','ready',?,?,?)`, id, payer.TenantID, now, now, now); err != nil {
				return err
			}
			return checkpoint(c, tx, id, "refined keywords")
		})
	}, func(_ context.Context, q string, limit int) (AssistantPublicAISearchResult, error) {
		searched++
		if q != "refined keywords" || limit != assistantPublicSearchLimit {
			t.Fatalf("wrong public retrieval parameters: %q %d", q, limit)
		}
		if searched == 1 {
			return AssistantPublicAISearchResult{Items: []AssistantPublicAIHit{{Kind: "channel_post", Excerpt: "first stale fixture excerpt", URL: "https://t.me/publicfixture/8"}}}, nil
		}
		return AssistantPublicAISearchResult{Items: []AssistantPublicAIHit{
			{Kind: "channel_post", URL: "https://t.me/publicfixture/9"},
			{Kind: "news", URL: "https://wiki.example.test/wiki/-10011/page/verified-news"},
			{Kind: "contribution", URL: "https://wiki.example.test/w/public-space/pages/verified-page"},
			{Kind: "contribution", URL: "https://wiki.example.test/private/hidden", Excerpt: "unsafe fixture excerpt"},
		}}, nil
	})
	if submit(13, 55, 55, "private", "/ai_search_public raw keywords", "", "assistant-secret") != 200 || state(13) != "ignored" {
		t.Fatal("direct message guessed a payer group")
	}
	if submit(14, 66, groupID, "supergroup", "/ai_search_public raw keywords", "", "assistant-secret") != 200 || state(14) != "ignored" {
		t.Fatal("unlinked actor gained access to paid public search")
	}
	foreign, foreignCommunity, err := r.repo.CreateTenant(ctx, "public-ai-foreign", "Foreign", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	foreignCtx := tenant.WithContext(ctx, tenant.Context{TenantID: foreign.ID, CommunityID: foreignCommunity.ID})
	const foreignGroupID = -1004011203
	if _, err = r.repo.BindManagedChat(foreignCtx, foreignCommunity.ID, foreignGroupID, tenant.ChatTypeSupergroup, "foreign group", ""); err != nil {
		t.Fatal(err)
	}
	if submit(17, 55, 55, "private", "/ai_search_public "+formatID(foreignGroupID)+" raw keywords", "", "assistant-secret") != 200 || state(17) != "ignored" {
		t.Fatal("a linked owner could charge the tenant of an unrelated group")
	}
	privateSearch := "/ai_search_public " + formatID(groupID) + " raw keywords"
	if submit(15, 55, 55, "private", privateSearch, "", "assistant-secret") != 200 ||
		submit(15, 55, 55, "private", privateSearch, "", "assistant-secret") != 200 {
		t.Fatal("linked payer's direct message was not accepted")
	}
	beforeSend = sends.Load()
	process()
	if state(15) != "pending" || planned != 1 || searched != 0 || sends.Load() != beforeSend {
		t.Fatal("pending usage was sent, retrieved, or planned again")
	}
	if _, err := db.Exec(`UPDATE billing_inference_calls SET state='settled' WHERE tenant_id=? AND id=(SELECT billing_call_id FROM assistant_replies WHERE tenant_id=? AND bot_id=43 AND update_id=15)`, ten.ID, ten.ID); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(20 * time.Second)
	flood.Store(true)
	process()
	if state(15) != "pending" || planned != 1 || searched != 1 || sends.Load() != beforeSend {
		t.Fatal("delivery rate limit did not preserve the plan-only checkpoint")
	}
	var planPayload string
	if err := db.QueryRow(`SELECT evidence FROM assistant_replies WHERE tenant_id=? AND bot_id=43 AND update_id=15`, ten.ID).Scan(&planPayload); err != nil ||
		planPayload != `{"public_ai_plan":"refined keywords"}` {
		t.Fatalf("durable reply contains unexpected content: %q %v", planPayload, err)
	}
	process()
	publicReply, _ := last.Load().(string)
	if state(15) != "done" || planned != 1 || searched != 2 || sends.Load() != beforeSend+1 ||
		!strings.Contains(publicReply, "https://t.me/publicfixture/9") || !strings.Contains(publicReply, "/page/verified-news") ||
		!strings.Contains(publicReply, "/pages/verified-page") || strings.Contains(publicReply, "stale fixture") || strings.Contains(publicReply, "unsafe fixture") {
		t.Fatalf("delivery did not use freshly verified public citations: %q", publicReply)
	}
	in(16, 55, "/ai_search_public raw keywords")
	if _, err := db.Exec(`UPDATE tenant_members SET role='community_member' WHERE tenant_id=? AND user_id=?`, ten.ID, actor); err != nil {
		t.Fatal(err)
	}
	process()
	if state(16) != "rejected" || planned != 1 || searched != 2 {
		t.Fatal("queued command spent tenant balance after permission changed")
	}
	if _, err := db.Exec(`UPDATE tenant_members SET role='tenant_owner' WHERE tenant_id=? AND user_id=?`, ten.ID, actor); err != nil {
		t.Fatal(err)
	}
	_, err = r.linkedActor(ctx, ten.ID, co.ID, 88)
	if err != nil {
		t.Fatal(err)
	}
	// One tenant cannot consume the protected account capacity or delay an unrelated chat's 429.
	clock = clock.Add(time.Minute)
	for j := range 8 {
		in(100+int64(j), 88, "/help")
	}
	for j := range 30 {
		in(200+int64(j), 1000+int64(j), "/help")
	}
	var queued, limited int
	if err = db.QueryRow(`SELECT SUM(CASE WHEN status='pending' THEN 1 ELSE 0 END),SUM(CASE WHEN status='limited' THEN 1 ELSE 0 END)
	 FROM telegram_webhook_inbox WHERE account_id='assistant' AND tenant_id=? AND update_id>=100`, ten.ID).Scan(&queued, &limited); err != nil || queued != 24 || limited != 14 {
		t.Fatalf("durable tenant/user admission queued=%d limited=%d: %v", queued, limited, err)
	}
	if state(104) != "limited" {
		t.Fatal("per-user command limit ignored")
	}
	r.account = "stress"
	r.botID = 445566
	addLimiterTenant := func(id string) {
		t.Helper()
		if _, err := db.Exec("INSERT INTO tenants (id,slug,name,status) VALUES (?,?,?,'active')", id, "limiter-"+id, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"hot", "quiet", "quiet2"} {
		addLimiterTenant(id)
	}
	allowed := 0
	const attempts = 240
	for j := 0; j < attempts; j++ {
		wait, err := r.reserveSend(ctx, "hot", int64(-5000-j), ratelimit.PriorityBackground, 1)
		if err != nil {
			t.Fatal(err)
		}
		if wait == 0 {
			allowed++
		}
	}
	if allowed != 5 {
		t.Fatalf("expected tenant burst 5; got %d", allowed)
	}
	for j := 0; j < 20; j++ {
		id := fmt.Sprintf("noise-%d", j)
		addLimiterTenant(id)
		_, err = r.reserveSend(ctx, id, int64(-10000-j), ratelimit.PriorityBackground, 1)
		if err != nil {
			t.Fatal(err)
		}
	}
	if wait, err := r.reserveSend(ctx, "quiet", -3000, ratelimit.PrioritySafety, 1); err != nil || wait != 0 {
		t.Fatalf("noise consumed safety reserve: %v %v", wait, err)
	}
	if err = r.floodWait(ctx, -3000, time.Minute); err != nil {
		t.Fatal(err)
	}
	if wait, err := r.reserveSend(ctx, "quiet2", -3001, ratelimit.PriorityInteractive, 1); err != nil || wait != 0 {
		t.Fatalf("flood wait leaked across chats %v %v", wait, err)
	}
	if wait, err := r.reserveSend(ctx, "quiet", -3000, ratelimit.PrioritySafety, 1); err != nil || wait < time.Minute {
		t.Fatal("chat cooldown missing")
	}
	t.Logf("at one instant: background tenant admitted %d/%d, a separate tenant's P0 and P1 admitted without delay", allowed, attempts)
	r.account = "turn-test"
	add := func(id int64, tid, kind string) {
		_, err := db.Exec(`INSERT INTO telegram_webhook_inbox(account_id,bot_id,update_id,tenant_id,partition_key,kind,payload,status,available_at,created_at) VALUES(?,?,?,?,?,?,'{}','pending',?,?)`, r.account, r.botID, id, tid, formatID(id), kind, clock.UnixMilli()-1000, clock.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	quiet, _, err := r.repo.CreateTenant(ctx, "quiet", "Quiet", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	for j := int64(1); j <= 60; j++ {
		add(j, ten.ID, "noop")
	}
	add(80, quiet.ID, "noop")
	runTurn := func() {
		t.Helper()
		worked, err := r.ProcessOne(ctx)
		if !worked || err != nil {
			t.Fatal("turn", worked, err)
		}
	}
	runTurn()
	runTurn()
	queueState := func(id int64) string {
		var v string
		if err := db.QueryRow("SELECT status FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? AND update_id=?", r.account, r.botID, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if queueState(80) != "invalid" || queueState(2) != "pending" {
		t.Fatal("noisy tenant monopolized second turn")
	}
	add(100, quiet.ID, "guard")
	if _, err = db.Exec("UPDATE telegram_webhook_inbox SET payload=? WHERE account_id=? AND update_id=100", `{"chat_id":-10099999}`, r.account); err != nil {
		t.Fatal(err)
	}
	runTurn()
	if queueState(100) != "done" || queueState(2) != "pending" {
		t.Fatal("P0 behind low priority backlog")
	}
	t.Log("quiet tenant served on claim 2 of 61; P0 selected ahead of 59 older jobs")

}
