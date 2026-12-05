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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"
)

const sqliteSchema = distributionSchema + `
CREATE TABLE assistant_source_permissions(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,telegram_message_id INTEGER,revision INTEGER,PRIMARY KEY(tenant_id,community_id,managed_chat_id,telegram_message_id));
CREATE TABLE telegram_dispatch_turns(tenant_id TEXT,account_id TEXT,bot_id INTEGER,served_at INTEGER,PRIMARY KEY(account_id,bot_id,tenant_id));
CREATE TABLE tenants(id TEXT PRIMARY KEY,slug TEXT,name TEXT,status TEXT,default_locale TEXT,timezone TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE communities(id TEXT PRIMARY KEY,tenant_id TEXT,slug TEXT,name TEXT,locale TEXT,telegram_admin_sync_policy TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE managed_chats(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,telegram_chat_id INTEGER UNIQUE,chat_type TEXT,title TEXT,username TEXT,enabled INTEGER,verified_at TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE user_identities(user_id TEXT,provider TEXT,subject TEXT);
CREATE TABLE chat_bind_challenges(challenge_hash BLOB PRIMARY KEY,tenant_id TEXT,community_id TEXT,actor_id TEXT,bot_id INTEGER,picker_id INTEGER,expires_at TEXT,telegram_user_id INTEGER,telegram_chat_id INTEGER,is_channel INTEGER DEFAULT 0,UNIQUE(bot_id,picker_id));
CREATE TABLE private_knowledge_archives(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,enabled INTEGER,enabled_since INTEGER,revision INTEGER,PRIMARY KEY(tenant_id,community_id,managed_chat_id),FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE);
CREATE TABLE private_knowledge_sources(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,telegram_message_id INTEGER,telegram_pts INTEGER,revision INTEGER,published_at INTEGER,deleted INTEGER,content TEXT,PRIMARY KEY(tenant_id,community_id,managed_chat_id,telegram_message_id),FOREIGN KEY(tenant_id,community_id,managed_chat_id) REFERENCES private_knowledge_archives(tenant_id,community_id,managed_chat_id) ON DELETE CASCADE);
CREATE TABLE private_knowledge_source_clocks(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,telegram_message_id INTEGER,changed_at INTEGER,bot_update_id INTEGER,PRIMARY KEY(tenant_id,community_id,managed_chat_id,telegram_message_id),FOREIGN KEY(tenant_id,community_id,managed_chat_id,telegram_message_id) REFERENCES private_knowledge_sources(tenant_id,community_id,managed_chat_id,telegram_message_id) ON DELETE CASCADE);
CREATE TABLE telegram_webhook_inbox(account_id TEXT,bot_id INTEGER,update_id INTEGER,tenant_id TEXT,partition_key TEXT,kind TEXT,payload TEXT,status TEXT,lease_id TEXT DEFAULT '',available_at INTEGER,created_at INTEGER,attempts INTEGER DEFAULT 0,PRIMARY KEY(account_id,bot_id,update_id));
CREATE TABLE telegram_webhook_send_limits(account_id TEXT,bot_id INTEGER,bucket_key TEXT,next_ms INTEGER DEFAULT 0,cooldown_until INTEGER DEFAULT 0,PRIMARY KEY(account_id,bot_id,bucket_key));
CREATE TABLE telegram_webhook_partitions(account_id TEXT,bot_id INTEGER,partition_key TEXT,lease_id TEXT DEFAULT '',lease_until INTEGER DEFAULT 0,PRIMARY KEY(account_id,bot_id,partition_key));
`

func TestInboxAndTenantDispatch(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fixture.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA foreign_keys=ON;" + sqliteSchema); err != nil {
		t.Fatal(err)
	}
	exercise(t, db, database.DialectSQLite)
}

func TestMySQLWebhookIngress(t *testing.T) {
	withMySQLIngress(t, exercise)
}

func TestMySQLMainInboxConcurrentChats(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, dialect database.Dialect) {
		entered := make(chan int64, 6)
		releaseAll := make(chan struct{})
		release := make(map[int64]chan struct{}, 5)
		for chat := int64(101); chat <= 105; chat++ {
			release[chat] = make(chan struct{})
		}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/bot123:test/getMe" {
				fmt.Fprint(w, `{"ok":true,"result":{"id":123,"is_bot":true,"username":"FixtureBot"}}`)
				return
			}
			var payload struct {
				ChatID int64 `json:"chat_id"`
			}
			if req.URL.Path != "/bot123:test/sendMessage" || json.NewDecoder(req.Body).Decode(&payload) != nil {
				t.Errorf("unexpected Telegram request: %s", req.URL.Path)
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			select {
			case entered <- payload.ChatID:
			case <-req.Context().Done():
				return
			}
			select {
			case <-release[payload.ChatID]:
			case <-releaseAll:
			case <-req.Context().Done():
				return
			}
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":9}}`)
		}))
		defer upstream.Close()
		dir := t.TempDir()
		env := filepath.Join(dir, ".env")
		if err := os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=123:test\nTELEGRAM_WEBHOOK_SECRET=test-secret\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := config.New(env, filepath.Join(dir, "config.json"))
		r, err := NewMain(cfg, database.NewPlatformDB(db), dialect, tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL)), nil)
		if err != nil || r == nil {
			t.Fatalf("initialize main runtime: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		ten, community, err := r.repo.CreateTenant(ctx, "concurrent-main", "Concurrent main", "en-US", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
		enqueue := func(id int, chat int64) {
			t.Helper()
			scope := tenant.WithContext(ctx, tenant.Context{TenantID: ten.ID, CommunityID: community.ID, ActorID: database.NewUUIDv7Hex()})
			challenge, err := r.onboarding.CreateBindChallenge(scope, community.ID, r.botID, "FixtureBot")
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"chat":{"type":"private","id":%d},"from":{"id":%d},"text":"/start bind_%s"}}`, id, id, chat, chat, challenge.Token)
			req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(body)).WithContext(ctx)
			req.Header.Set(botapi.HeaderSecretToken, "test-secret")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, req)
			if response.Code != http.StatusOK {
				t.Fatalf("enqueue %d: HTTP %d", id, response.Code)
			}
		}
		enqueue(1, 101)
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		next := func() int64 {
			t.Helper()
			select {
			case chat := <-entered:
				return chat
			case <-ctx.Done():
				t.Fatalf("waiting for concurrent delivery: %v", ctx.Err())
				return 0
			}
		}
		if chat := next(); chat != 101 {
			t.Fatalf("expected first conversation, got %d", chat)
		}
		for i, chat := range []int64{101, 102, 103, 104, 105} {
			enqueue(i+2, chat)
		}
		initial := map[int64]bool{101: true}
		var other int64
		for range 3 {
			other = next()
			initial[other] = true
		}
		if len(initial) != 4 {
			t.Fatalf("expected four different conversations in flight: %v", initial)
		}
		close(release[other])
		if chat := next(); initial[chat] {
			t.Fatalf("conversation %d was dispatched twice before the first delivery completed", chat)
		}
		var status string
		if err := db.QueryRowContext(ctx, `SELECT status FROM telegram_webhook_inbox WHERE account_id='main' AND bot_id=123 AND update_id=2`).Scan(&status); err != nil || status != "pending" {
			t.Fatalf("later update in the blocked conversation: %s %v", status, err)
		}
		close(releaseAll)
		if chat := next(); chat != 101 {
			t.Fatalf("expected the remaining update from the first conversation, got %d", chat)
		}
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			var delivered int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM telegram_webhook_inbox WHERE account_id='main' AND bot_id=123 AND status='done'`).Scan(&delivered); err != nil {
				t.Fatal(err)
			}
			if delivered == 6 {
				break
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatalf("completed %d of 6 deliveries", delivered)
			}
		}
	})
}

func withMySQLIngress(t *testing.T, exercise func(*testing.T, *sql.DB, database.Dialect)) {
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
	name := "sakura_ingress_" + database.NewUUIDv7Hex()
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
	exercise(t, db, database.DialectMySQL)
}

func exercise(t *testing.T, db *sql.DB, dialect database.Dialect) {
	var sent, registered, attempts atomic.Int32
	var failMode atomic.Int32
	var keys atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/bot123:test/getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":123,"is_bot":true,"username":"FixtureBot"}}`)
		case "/bot123:test/setWebhook":
			var body struct {
				Secret  string   `json:"secret_token"`
				URL     string   `json:"url"`
				Drop    bool     `json:"drop_pending_updates"`
				Allowed []string `json:"allowed_updates"`
			}
			want := []string{"message", "edited_message", "channel_post", "edited_channel_post", "chat_member", "my_chat_member"}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Secret != "test-secret" || body.Drop || !slices.Equal(body.Allowed, want) || !strings.HasSuffix(body.URL, "/webhooks/telegram/bot/main") {
				t.Error("invalid setWebhook request")
			}
			registered.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot123:test/sendMessage":
			attempts.Add(1)
			if failMode.Load() == 1 {
				w.WriteHeader(429)
				fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"retry","parameters":{"retry_after":2}}`)
				return
			}
			if failMode.Load() == 2 {
				fmt.Fprint(w, `not a Telegram receipt`)
				return
			}
			var body struct {
				Chat   int64 `json:"chat_id"`
				Markup struct {
					Keyboard [][]struct {
						Request struct {
							ID int32 `json:"request_id"`
						} `json:"request_chat"`
					} `json:"keyboard"`
				} `json:"reply_markup"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Chat != 55 || len(body.Markup.Keyboard) != 1 || len(body.Markup.Keyboard[0]) != 2 {
				t.Error("incorrect Telegram picker")
				return
			}
			keys.Store(body.Markup.Keyboard[0][1].Request.ID)
			sent.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":9}}`)
		default:
			t.Errorf("unexpected API path %s", req.URL.Path)
		}
	}))
	defer upstream.Close()
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if err := os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=123:test\nTELEGRAM_WEBHOOK_SECRET=test-secret\nTELEGRAM_WEBHOOK_PUBLIC_URL=https://fixture.test/webhooks/telegram/bot/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	platform := database.NewPlatformDB(db)
	mk := func() *Runtime {
		r, err := NewMain(cfg, platform, dialect, tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL)), nil)
		if err != nil || r == nil {
			t.Fatalf("init: %v", err)
		}
		return r
	}
	r, r2 := mk(), mk()
	now := time.Now()
	r.now = func() time.Time { return now }
	r2.now = r.now
	ctx := t.Context()
	if id, name := r.Identity(ctx); id != 123 || name != "FixtureBot" {
		t.Fatal("invalid Bot identity")
	}
	if registered.Load() != 0 {
		t.Fatal("implicitly registered")
	}
	if err := r.register(ctx); err != nil || registered.Load() != 1 {
		t.Fatal("registration failed", err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
	receive := func(account, secret, raw string) int {
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/"+account, strings.NewReader(raw))
		req.Header.Set(botapi.HeaderSecretToken, secret)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w.Code
	}
	post := func(raw string) {
		t.Helper()
		if status := receive("main", "test-secret", raw); status != 200 {
			t.Fatalf("webhook status %d", status)
		}
	}
	state := func(id int64) (string, string) {
		t.Helper()
		var state, payload string
		if err := db.QueryRow("SELECT status,payload FROM telegram_webhook_inbox WHERE account_id='main' AND bot_id=123 AND update_id=?", id).Scan(&state, &payload); err != nil {
			t.Fatal(err)
		}
		return state, payload
	}
	process := func() {
		t.Helper()
		if ok, err := r2.ProcessOne(ctx); !ok || err != nil {
			t.Fatalf("consume: %v %v", ok, err)
		}
	}
	if receive("main", "bad", `{"update_id":22}`) != 401 || receive("other", "test-secret", `{"update_id":22}`) != 401 || receive("main", "test-secret", `{}`) != 400 {
		t.Fatal("invalid envelope accepted")
	}
	newTenant := func(slug string) (context.Context, string) {
		ten, c, err := r.repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		return tenant.WithContext(ctx, tenant.Context{TenantID: ten.ID, CommunityID: c.ID, ActorID: database.NewUUIDv7Hex()}), c.ID
	}
	a, ca := newTenant("a")
	b, cb := newTenant("b")
	challenge, err := r.onboarding.CreateBindChallenge(a, ca, r.botID, "FixtureBot")
	if err != nil {
		t.Fatal(err)
	}
	first := fmt.Sprintf(`{"update_id":10,"message":{"message_id":1,"chat":{"type":"private","id":55},"from":{"id":55},"text":"/start bind_%s"}}`, challenge.Token)
	post(first)
	post(first)
	if _, payload := state(10); strings.Contains(payload, challenge.Token) {
		t.Fatal("stored bearer token")
	}
	failMode.Store(1)
	process()
	if s, _ := state(10); s != "pending" || attempts.Load() != 1 {
		t.Fatal("429 not deferred")
	}
	if ok, err := r.ProcessOne(ctx); ok || err != nil {
		t.Fatal("rate limit not respected")
	}
	now = now.Add(3 * time.Second)
	failMode.Store(0)
	done := make(chan error, 2)
	for _, x := range []*Runtime{r, r2} {
		go func() { _, err := x.ProcessOne(ctx); done <- err }()
	}
	if e1, e2 := <-done, <-done; e1 != nil || e2 != nil || sent.Load() != 1 {
		t.Fatalf("duplicate workers: sent=%d %v %v", sent.Load(), e1, e2)
	}
	if s, p := state(10); s != "done" || p != "" || keys.Load() >= 0 {
		t.Fatal("picker not completed")
	}
	shared := fmt.Sprintf(`{"update_id":11,"message":{"chat":{"type":"private","id":55},"from":{"id":55},"chat_shared":{"request_id":%d,"chat_id":-1002222333}}}`, keys.Load())
	post(shared)
	process()
	var got int64
	if err := db.QueryRow("SELECT telegram_chat_id FROM chat_bind_challenges WHERE bot_id=123 AND picker_id=?", -keys.Load()).Scan(&got); err != nil || got != -1002222333 {
		t.Fatal("chat selection not recorded", err)
	}
	post(strings.Replace(first, `"update_id":10`, `"update_id":12`, 1))
	failMode.Store(2)
	process()
	post(strings.Replace(first, `"update_id":10`, `"update_id":12`, 1))
	if s, p := state(12); s != "unknown" || p != "" {
		t.Fatal("ambiguous send was retried")
	}
	if ok, _ := r.RetryFailed(ctx, 12); ok {
		t.Fatal("ambiguous send requeued")
	}
	tgID := int64(-1001111222333)
	bind := func(scope context.Context, c string) *tenant.ManagedChat {
		chat, err := r.repo.BindManagedChat(scope, c, tgID, tenant.ChatTypeChannel, "archive", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = r.archive.SetEnabled(scope, *chat, true); err != nil {
			t.Fatal(err)
		}
		return chat
	}
	chat := bind(a, ca)
	date := time.Now().Unix() + 1
	channel := func(updateID int64, kind string, edited int64, text string) string {
		return fmt.Sprintf(`{"update_id":%d,"%s":{"message_id":5,"date":%d,"edit_date":%d,"chat":{"type":"channel","id":%d},"text":%q}}`, updateID, kind, date, edited, tgID, text)
	}
	post(channel(101, "edited_channel_post", date+3, "edited"))
	post(channel(100, "channel_post", 0, "original"))
	process()
	process()
	list := func(scope context.Context, chat *tenant.ManagedChat) []knowledgearchive.Source {
		page, err := r.archive.List(scope, *chat, knowledgearchive.Cursor{}, 5)
		if err != nil {
			t.Fatal(err)
		}
		return page.Items
	}
	if items := list(a, chat); len(items) != 1 || items[0].Text != "edited" || items[0].Revision != 2 {
		t.Fatalf("order: %+v", items)
	}
	post(channel(98, "channel_post", 0, "stale"))
	process()
	// MTProto and Webhook sequence numbers are unrelated. Only a newer edit can replace this text.
	if err := r.archive.Apply(a, *chat, 3, []knowledgearchive.Mutation{{MessageID: 5, PublishedAt: date, ChangedAt: date + 2, Text: "old MT edit"}}); err != nil {
		t.Fatal(err)
	}
	if items := list(a, chat); items[0].Text != "edited" || items[0].Revision != 2 {
		t.Fatal("stale transport won")
	}
	post(channel(102, "edited_channel_post", date+5, "pending private"))
	// Exhaust retryable storage failures; replay is scoped to this Bot and retains the original tenant binding.
	if _, err := db.Exec(`UPDATE telegram_webhook_inbox SET status='working',lease_id='test-lease' WHERE account_id='main' AND bot_id=123 AND update_id=102`); err != nil {
		t.Fatal(err)
	}
	if err := r.retry(ctx, entry{id: 102, lease: "test-lease", attempts: maxAttempts - 1}); err != nil {
		t.Fatal(err)
	}
	issues, err := r.RecentIssues(ctx)
	if err != nil || len(issues) < 2 || issues[0].UpdateID != 102 || !issues[0].Retryable {
		t.Fatalf("dead letters: %+v %v", issues, err)
	}
	if ok, err := r2.RetryFailed(ctx, 102); !ok || err != nil {
		t.Fatalf("replay: %v %v", ok, err)
	}
	if err := r.repo.RemoveManagedChat(a, ca, chat.ID); err != nil {
		t.Fatal(err)
	}
	other := bind(b, cb)
	process()
	post(channel(102, "edited_channel_post", date+5, "pending private"))
	if items := list(b, other); len(items) != 0 {
		t.Fatal("rebound chat received old tenant text")
	}
	if _, err = r.archive.SetEnabled(b, *other, false); err != nil {
		t.Fatal(err)
	}
	post(channel(103, "channel_post", 0, "no consent"))
	if s, p := state(103); s != "ignored" || p != "" {
		t.Fatal("queued private text without consent")
	}
}
