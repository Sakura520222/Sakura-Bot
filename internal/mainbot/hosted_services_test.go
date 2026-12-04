// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
	_ "modernc.org/sqlite"
)

// Exercise the single WebUI with native ingress and the QA polling management view.
// Construction, HTTP requests and shutdown use no Telegram network.
func TestInPlaceServesLegacyAndTenantRoutesTogether(t *testing.T) {
	tmp := t.TempDir()
	en := filepath.Join(tmp, ".env")
	if e := os.WriteFile(en, []byte("TELEGRAM_BOT_TOKEN=123:fixture\nTELEGRAM_API_ID=987654\nTELEGRAM_API_HASH=fixture-api-hash\nQA_BOT_TOKEN=456:fixture\nQA_BOT_ENABLED=true\nSAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nSAKURA_MULTI_REPLICA=false\nSAKURA_HOSTED_USERBOTS=true\nSAKURA_EDGE_RELAY=true\nSAKURA_MASTER_KEK=v1:fixture-long-enough-key\nCUSTOM_BOT_WEBHOOK_ORIGIN=https://fixture.test\n"), 0600); e != nil {
		t.Fatal(e)
	}
	cfg := config.New(en, filepath.Join(tmp, "config.json"))
	raw, e := sql.Open("sqlite", ":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	if _, e = raw.Exec("CREATE TABLE tenant_custom_bots (bot_id INTEGER)"); e != nil {
		t.Fatal(e)
	}
	db := database.NewPlatformDB(raw)
	ledger := billing.NewService(db, database.DialectSQLite)
	botAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot123:fixture/getMe" {
			t.Errorf("unexpected Bot API call %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":{"id":123,"is_bot":true,"username":"fixture_agent_bot"}}`)
	}))
	t.Cleanup(botAPI.Close)
	deps := webapi.Deps{Config: cfg, Context: context.Background(), DirectBotAPI: tg.NewDirectBotAPI(tg.WithDirectBaseURL(botAPI.URL)), Billing: ledger,
		Agents: webapi.OpenAgentRuntime(cfg, db, ledger), KnowledgeArchive: knowledgearchive.NewStore(db.Scoped(), database.DialectSQLite), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if e := attachHostedArchive(cfg, db, ledger, &deps); e != nil {
		t.Fatal(e)
	}
	accounts, e := attachHostedAccounts(cfg, db, &deps, true)
	if e != nil {
		t.Fatal(e)
	}
	if deps.ControlPlane || deps.HostedUserBots == nil || deps.EdgeRelay == nil || deps.CustomBots == nil || deps.TenantLifecycle == nil || deps.ManagedGuard == nil || deps.Distribution == nil || deps.WebhookQueue == nil || deps.HostedAssistant == nil || !accounts.externalQA {
		t.Fatal("in-place facilities or transport ownership incomplete")
	}
	if accounts.main.Handler != nil || deps.HostedAssistant.Handler != nil {
		t.Fatal("main or polling QA registered a second receiver")
	}
	if deps.AgentApprovalBotIdentity == nil || deps.BindingBotIdentity != nil || deps.WebhookHandler != nil {
		t.Fatal("native Agent approval must expose only its own Bot identity")
	}
	if id, username := deps.AgentApprovalBotIdentity(t.Context()); id != 123 || username != "fixture_agent_bot" {
		t.Fatal("native Agent approval did not verify the configured Main Bot")
	}
	if accounts.userbotTransport.AppID != 987654 || deps.ResolveDistributionSource == nil || deps.CheckDistributionTarget == nil {
		t.Fatal("original task role cannot collect external channels")
	}
	srv := webapi.New(deps)
	token, e := webapi.CreateAccessToken("admin", cfg.TelegramBotToken(), time.Now().UTC())
	if e != nil {
		t.Fatal(e)
	}
	query := func(method, path string, want int, body string) {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != want || !strings.Contains(w.Body.String(), body) {
			t.Fatalf("%s %s => %d %s", method, path, w.Code, w.Body.String())
		}
	}
	query(http.MethodGet, "/api/wiki/account/session", 200, `"enabled":false`)
	query(http.MethodGet, "/api/v1/auth/session", 200, `"legacy_admin_access":true`)
	query(http.MethodGet, "/api/v1/tenants/current", 200, "tenant_id")
	query(http.MethodPost, "/webhooks/telegram/bot/main", 404, "")
	query(http.MethodPost, "/webhooks/telegram/bot/assistant", 404, "")
}
