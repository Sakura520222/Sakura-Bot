// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-sql-driver/mysql"
)

type customVerify struct{}

func (customVerify) VerifyChat(_ context.Context, id, user int64) (tenantstore.VerifiedChat, error) {
	if id != -1001234567890 || user != 55 {
		return tenantstore.VerifiedChat{}, tenantstore.ErrInvalidBindChat
	}
	return tenantstore.VerifiedChat{Type: tenant.ChatTypeChannel, Title: "Fixture channel"}, nil
}

func TestMySQLCustomBotTenantLifecycle(t *testing.T) {
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN is not configured")
	}
	dc, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	dc.DBName = ""
	admin, err := sql.Open("mysql", dc.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "sakura_custom_bot_test_" + database.NewUUIDv7Hex()
	if _, err := admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	}()
	dc.DBName = name
	db, err := sql.Open("mysql", dc.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = name
	if _, err := runner.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	if again, err := runner.Apply(ctx, db); err != nil || len(again.Applied) != 0 {
		t.Fatalf("repeated migration %+v %v", again, err)
	}
	var endpoint, secret string
	var registeredUpdates []string
	var registrations int
	var pickerID int32
	sent := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, method, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/bot"), "/")
		if !ok {
			t.Error("bad upstream path")
			return
		}
		switch method {
		case "getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":765,"is_bot":true,"username":"WhiteLabelBot","first_name":"Community Desk"}}`)
		case "setWebhook":
			var input struct {
				URL     string   `json:"url"`
				Secret  string   `json:"secret_token"`
				Allowed []string `json:"allowed_updates"`
				Drop    bool     `json:"drop_pending_updates"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Secret) < 32 || len(input.Allowed) != 2 || input.Allowed[0] != "message" || input.Allowed[1] != "chat_member" || input.Drop {
				t.Error("invalid custom registration")
			}
			endpoint, secret = input.URL, input.Secret
			registeredUpdates = input.Allowed
			registrations++
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "getWebhookInfo":
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"url": endpoint, "allowed_updates": registeredUpdates}})
		case "deleteWebhook":
			endpoint = ""
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "sendMessage":
			var in struct {
				Chat   int64 `json:"chat_id"`
				Markup struct {
					Keys [][]struct {
						Request struct {
							ID int32 `json:"request_id"`
						} `json:"request_chat"`
					} `json:"keyboard"`
				} `json:"reply_markup"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Chat != 55 || len(in.Markup.Keys) != 1 || len(in.Markup.Keys[0]) != 2 {
				t.Error("invalid branded picker")
				return
			}
			pickerID = in.Markup.Keys[0][1].Request.ID
			sent++
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":33}}`)
		default:
			t.Errorf("unexpected method %s", method)
			w.WriteHeader(400)
		}
	}))
	defer up.Close()
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if err := os.WriteFile(env, []byte("SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=123:mainFixture\nQA_BOT_TOKEN=124:qaFixture\nSAKURA_MASTER_KEK=v1:demo-only-test-key-32-characters\nCUSTOM_BOT_WEBHOOK_ORIGIN=https://fixture.test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	pdb := database.NewPlatformDB(db)
	bill := billing.NewService(pdb, database.DialectMySQL)
	svc := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	manager, err := OpenCustomAccounts(cfg, pdb, database.DialectMySQL, tg.NewDirectBotAPI(tg.WithDirectBaseURL(up.URL)), bill, nil)
	if err != nil || manager == nil {
		t.Fatalf("open custom manager %v", err)
	}
	user := func(name string) (context.Context, string) {
		if _, err := svc.CreateInviteCode(ctx, "", "JOIN-"+name, 1, time.Hour); err != nil {
			t.Fatal(err)
		}
		tokens, err := svc.RegisterWithInvite(ctx, "JOIN-"+name, name, name, "NotRealPassword123", name, "en-US", "", "")
		if err != nil {
			t.Fatal(err)
		}
		c := tenant.WithContext(ctx, tenant.Context{TenantID: tokens.Principal.TenantID, ActorID: tokens.Principal.UserID, Roles: tokens.Principal.Roles})
		com, err := repo.DefaultCommunityID(c)
		if err != nil {
			t.Fatal(err)
		}
		return c, com
	}
	a, comA := user("tenant_a")
	b, comB := user("tenant_b")
	const token = "765:synthetic_key_a"
	if _, err := manager.Configure(a, "", token, 0); !errors.Is(err, billing.ErrEntitlementExceeded) {
		t.Fatalf("free plan: %v", err)
	}
	for _, c := range []context.Context{a, b} {
		if _, err := bill.UpsertSubscription(c, "pro", time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := manager.Configure(a, "", "123:mainFixture", 0); !errors.Is(err, ErrCustomConflict) {
		t.Fatalf("reserved bot: %v", err)
	}
	acc, err := manager.Configure(a, "", token, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Configure(b, "", token, 0); !errors.Is(err, ErrCustomConflict) {
		t.Fatalf("global bot ownership: %v", err)
	}
	if _, err := manager.Configure(b, acc.ID, token, acc.Generation); !errors.Is(err, ErrCustomInactive) {
		t.Fatalf("foreign rotation %v", err)
	}
	tid, err := tenant.RequireTenantID(a)
	if err != nil {
		t.Fatal(err)
	}
	setTenantStatus := func(status string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, "UPDATE tenants SET status=? WHERE id=?", status, tid); err != nil {
			t.Fatal(err)
		}
	}
	for _, status := range []string{"cooling", "deleting"} {
		setTenantStatus(status)
		if worked, err := manager.cycle(ctx); err != nil || worked {
			t.Fatalf("scheduled Custom Bot registration for %s tenant: %v %v", status, worked, err)
		}
		if err := manager.reconcile(ctx, acc.ID); err != nil || endpoint != "" {
			t.Fatalf("stale registration reached Telegram for %s tenant: %v", status, err)
		}
	}
	setTenantStatus("active")
	if err := manager.reconcile(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	if secret == "" || !strings.Contains(endpoint, acc.ID) {
		t.Fatal("no custom webhook configured")
	}
	// Reconcile a before-V70 active account using the same owned webhook
	// and retry identity once, without replacing an independently moved one.
	if _, err := db.ExecContext(ctx, "UPDATE tenant_custom_bots SET appeal_updates_v=0 WHERE id=?", acc.ID); err != nil {
		t.Fatal(err)
	}
	savedEndpoint, savedSecret := endpoint, secret
	endpoint, registeredUpdates = "https://external.test/webhook", []string{"message"}
	if err := manager.reconcile(ctx, acc.ID); err != nil || registrations != 1 || endpoint != "https://external.test/webhook" {
		t.Fatalf("migration modified externally registered webhook: %d %q %v", registrations, endpoint, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE tenant_custom_bots SET next_retry=0 WHERE id=?", acc.ID); err != nil {
		t.Fatal(err)
	}
	endpoint = savedEndpoint
	for range 2 {
		if err := manager.reconcile(ctx, acc.ID); err != nil {
			t.Fatal(err)
		}
	}
	if registrations != 2 || endpoint != savedEndpoint || secret != savedSecret {
		t.Fatalf("failed to reconcile Custom Bot exactly once: %d %q", registrations, endpoint)
	}
	var ciphertext string
	if err := db.QueryRow(`SELECT credential FROM tenant_custom_bots WHERE id=?`, acc.ID).Scan(&ciphertext); err != nil || strings.Contains(ciphertext, token) || strings.Contains(ciphertext, secret) {
		t.Fatal("custom credentials not sealed")
	}
	ac, cred, err := manager.Binding(a, acc.ID)
	if err != nil || cred != token || ac.AppealUpdatesVersion != 1 {
		t.Fatalf("owner binding %v", err)
	}
	if _, _, err := manager.Binding(b, acc.ID); !errors.Is(err, ErrCustomInactive) {
		t.Fatalf("foreign binding %v", err)
	}
	onboarding := tenantstore.NewOnboardingService(repo).WithManagedChatAdmission(bill.AdmitManagedChat)
	owned, err := onboarding.CreateBindChallenge(a, comA, ac.BotID, ac.Username)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(owned.DeepLink, "https://t.me/WhiteLabelBot?start=") {
		t.Fatal("incorrect branded URL")
	}
	other, err := onboarding.CreateBindChallenge(b, comB, ac.BotID, ac.Username)
	if err != nil {
		t.Fatal(err)
	}
	push := func(target, key, raw string) int {
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", target, strings.NewReader(raw))
		req.SetPathValue("account_id", strings.TrimPrefix(u.Path, "/webhooks/telegram/bot/"))
		req.Header.Set(botapi.HeaderSecretToken, key)
		w := httptest.NewRecorder()
		manager.ServeHTTP(w, req)
		return w.Code
	}
	start := func(id int, token string) string {
		return fmt.Sprintf(`{"update_id":%d,"message":{"chat":{"type":"private","id":55},"from":{"id":55},"text":"/start %s%s"}}`, id, tenantstore.BindTokenPrefix, token)
	}
	if push(endpoint, "bad", start(50, owned.Token)) != 401 {
		t.Fatal("invalid hook secret accepted")
	}
	if push(endpoint, secret, start(51, other.Token)) != 200 {
		t.Fatal("foreign challenge did not receive inert acknowledgment")
	}
	if err := manager.process(ctx, ac.ID); err != nil || sent != 0 {
		t.Fatal("foreign picker dispatched")
	}
	if _, err := db.Exec(`INSERT INTO telegram_webhook_send_limits (account_id,bot_id,bucket_key,next_ms,cooldown_until) VALUES ('main',123,'account',0,?)`, time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if push(endpoint, secret, start(52, owned.Token)) != 200 || push(endpoint, secret, start(52, owned.Token)) != 200 {
		t.Fatal("valid hook not accepted")
	}
	if err := manager.process(ctx, ac.ID); err != nil || sent != 1 || pickerID >= 0 {
		t.Fatalf("independent picker %d %v", sent, err)
	}
	if err := manager.process(ctx, ac.ID); err != nil || sent != 1 {
		t.Fatal("duplicate picker")
	}
	selection := fmt.Sprintf(`{"update_id":53,"message":{"chat":{"type":"private","id":55},"from":{"id":55},"chat_shared":{"request_id":%d,"chat_id":-1001234567890}}}`, pickerID)
	if push(endpoint, secret, selection) != 200 {
		t.Fatal("selection hook")
	}
	setTenantStatus("cooling")
	if worked, err := manager.cycle(ctx); err != nil || worked {
		t.Fatalf("scheduled an inbox item for a cooling tenant: %v %v", worked, err)
	}
	setTenantStatus("active")
	if _, err := manager.cycle(ctx); err != nil {
		t.Fatal(err)
	}
	chat, err := onboarding.WithChatBinding(manager.Attach(ac)).VerifyAndBindChat(a, comA, owned.Token, ac.BotID, customVerify{})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := repo.BoundCustomBot(a, chat.ID); err != nil || id != ac.ID {
		t.Fatalf("asset assignment %v", err)
	}
	if id, err := repo.BoundCustomBot(b, chat.ID); err != nil || id != "" {
		t.Fatal("foreign asset disclosed")
	}
	oldURL, oldSecret := endpoint, secret
	rotated, err := manager.Configure(a, ac.ID, "765:synthetic_key_b", ac.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if push(oldURL, oldSecret, start(55, owned.Token)) != 401 {
		t.Fatal("retired route accepted")
	}
	if err := manager.reconcile(ctx, ac.ID); err != nil || endpoint == oldURL || secret == oldSecret {
		t.Fatal("credential rotation failed")
	}
	if err := manager.Disable(a, ac.ID, ac.Generation); !errors.Is(err, ErrCustomConflict) {
		t.Fatalf("stale disable %v", err)
	}
	if err := manager.Disable(a, ac.ID, rotated.Generation); err != nil {
		t.Fatal(err)
	}
	if push(endpoint, secret, start(56, owned.Token)) != 401 {
		t.Fatal("disabled webhook accepted")
	}
	if err := manager.reconcile(ctx, ac.ID); err != nil || endpoint != "" {
		t.Fatalf("unregister %v", err)
	}
	var cleared bool
	if err := db.QueryRow(`SELECT credential IS NULL FROM tenant_custom_bots WHERE id=?`, ac.ID).Scan(&cleared); err != nil || !cleared {
		t.Fatal("retired ciphertext retained")
	}
}
